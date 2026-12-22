package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/arduinotoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"

	"github.com/wendylabsinc/wendy/go/internal/shared/mcudeploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// registerCloudAppsFn lets tests see whether a run reached cloud registration.
var registerCloudAppsFn = registerCloudApps

// Tests may substitute a local toolchain without touching the shared defaults.
var checkArduinoHostFn func(context.Context) error
var compileSketchFn func(context.Context, string, string, io.Writer) (*arduinotoolchain.Artifacts, error)

type mcuWatch struct{ state *watchDeployState }

func (w mcuWatch) Matches(key, hash string) bool { return w.state.matches(key, hash) }
func (w mcuWatch) Record(key, hash string)       { w.state.record(key, hash) }

func mcuOptions(opts runOptions) mcudeploy.Options {
	options := mcudeploy.Options{
		Target: deviceFlag, Service: opts.service, FleetDevices: opts.fleetDevices,
		Output: terminaloutput.Stderr, Report: reportMCU,
		CheckHost: checkArduinoHostFn, Compile: compileSketchFn,
	}
	if opts.isWatch() {
		options.Watch = mcuWatch{opts.watchState}
	}
	return options
}

func reportMCU(event mcudeploy.Event) {
	switch event.Stage {
	case mcudeploy.Notice:
		cliNotice("Notice: %s", event.Message)
	case mcudeploy.Compiling:
		cliLogln("Compiling microcontroller sketch %s...", event.Sketch)
	case mcudeploy.Unchanged:
		cliLogln("Microcontroller: unchanged since the last flash")
	case mcudeploy.Flashing:
		cliLogln("Flashing the microcontroller...")
	case mcudeploy.Completed:
		cliLogln("%s", mcuSummary(event.Result, event.AppID))
		if !event.Result.GetRouterActive() {
			cliNotice("Warning: Arduino router is not running; the sketch starts once it is")
		}
	}
}

func mcuError(err error) error {
	var e *mcudeploy.Error
	if !errors.As(err, &e) {
		return projectCheckError(err)
	}
	switch e.Kind {
	case mcudeploy.InvalidSketch:
		return classifyCommandError(errConfigInvalid, err)
	case mcudeploy.BuildFailed:
		return classifyCommandError(errBuildFailed, err)
	case mcudeploy.AgentUpdateRequired:
		return commandErrorf(errProjectTargetMismatch, "%w with 'wendy device update'", err)
	default:
		return classifyCommandError(errProjectTargetMismatch, err)
	}
}

func buildMCU(ctx context.Context, cwd string, appCfg *appconfig.AppConfig) error {
	return mcuError(mcudeploy.Build(ctx, cwd, appCfg, mcuOptions(runOptions{})))
}

type mcuPlan = mcudeploy.Plan

func preflightMCU(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, appCfg *appconfig.AppConfig, opts runOptions) (*mcuPlan, error) {
	plan, err := mcudeploy.Preflight(ctx, conn, cwd, appCfg, mcuOptions(opts))
	return plan, mcuError(err)
}

func deployMCU(ctx context.Context, conn *grpcclient.AgentConnection, plan *mcuPlan, appCfg *appconfig.AppConfig, opts runOptions) error {
	return mcuError(mcudeploy.Deploy(ctx, conn, plan, appCfg, mcuOptions(opts)))
}

func rejectMCUForProvider(appCfg *appconfig.AppConfig) error {
	return mcuError(mcudeploy.RejectForProvider(appCfg))
}

func mcuSketchOwner(v *agentpb.GetAgentVersionResponse) string {
	return mcudeploy.SketchOwner(v)
}

func mcuSummary(c *agentpbv2.FlashSketchResponse_Completed, appID string) string {
	state := func(written bool) string {
		if written {
			return "written"
		}
		return "unchanged"
	}
	s := fmt.Sprintf("Microcontroller: sketch %s, loader %s", state(c.GetSketchWritten()), state(c.GetLoaderWritten()))
	if prev := c.GetPreviousAppId(); prev != "" && prev != appID {
		s += fmt.Sprintf("; replaced the sketch of %s and stopped it (one sketch fits on the board)", prev)
	}
	return s
}

// invalidAppConfigError explains a wendy.json this CLI refuses. An entitlement
// type it does not know is usually a newer project on an older CLI.
func invalidAppConfigError(err error) error {
	out := commandErrorf(errConfigInvalid, "invalid wendy.json: %w", err)
	if strings.Contains(err.Error(), "unknown type") {
		return withNextSteps(out, "If the project uses a newer entitlement, this wendy ("+version.Version+") is too old for it: run `wendy update`.")
	}
	return out
}
