// Package mcudeploy checks, builds and flashes Arduino sketches alongside a
// Wendy project. Call Preflight before any project registration, then Deploy
// before starting the app on the same authenticated connection.
package mcudeploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/arduinotoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/osimage"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const (
	mcuFeaturePrefix = "mcu-flash:"
	// OwnerPrefix names the app whose sketch is on the chip now.
	OwnerPrefix = "mcu-sketch-owner:"
	// ContentUnknownFeature: an interrupted flash may have damaged the owner's sketch.
	ContentUnknownFeature = "mcu-sketch-unknown"
)

// Options controls target selection, incremental builds and optional reporting.
// The zero value performs a single, noninteractive deployment with no output.
type Options struct {
	Service      string
	FleetDevices []string
	Target       string
	Watch        Watch
	// Output receives tool output and the agent's final log lines on failure.
	Output io.Writer
	// Report receives synchronous progress events on the caller's goroutine.
	Report func(Event)
	// These optional toolchain overrides default to the pinned Arduino tools.
	CheckHost func(context.Context) error
	Compile   func(context.Context, string, string, io.Writer) (*arduinotoolchain.Artifacts, error)
}

// Watch tracks successfully flashed source hashes for one watch session.
// Record with an empty hash invalidates the previous success before a flash.
type Watch interface {
	Matches(key, hash string) bool
	Record(key, hash string)
}

// Stage identifies the current operation or an informational notice.
type Stage int

const (
	Notice Stage = iota
	Compiling
	Unchanged
	Flashing
	Completed
)

// Event carries a Notice message, a Compiling sketch path or a Completed result.
type Event struct {
	Stage   Stage
	Message string
	Sketch  string
	Result  *agentpbv2.FlashSketchResponse_Completed
	AppID   string
}

func (o Options) report(e Event) {
	if o.Report != nil {
		o.Report(e)
	}
}

func (o Options) output() io.Writer {
	if o.Output == nil {
		return io.Discard
	}
	return o.Output
}

// ErrorKind allows callers to distinguish invalid projects, build failures
// and incompatible targets without inspecting diagnostic text.
type ErrorKind int

const (
	InvalidSketch ErrorKind = iota
	BuildFailed
	TargetMismatch
	AgentUpdateRequired
)

// Error preserves the underlying cause for errors.Is and errors.As.
type Error struct {
	Kind ErrorKind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func failure(kind ErrorKind, format string, args ...any) error {
	return &Error{Kind: kind, Err: fmt.Errorf(format, args...)}
}

var errMCUNeedsUnoQ = failure(TargetMismatch, `this project has a microcontroller sketch (wendy.json "mcu"); only Arduino UNO Q supports it`)

// compileSketch compiles into a per-sketch build dir so the next run is incremental.
func compileSketch(ctx context.Context, sketchDir, profile string, out io.Writer) (*arduinotoolchain.Artifacts, error) {
	cli, err := arduinotoolchain.EnsureCLI(ctx, out)
	if err != nil {
		return nil, err
	}
	buildDir, err := mcuBuildDir(sketchDir)
	if err != nil {
		return nil, err
	}
	return arduinotoolchain.Compile(ctx, cli, sketchDir, profile, buildDir, out, out)
}

func mcuBuildDir(sketchDir string) (string, error) {
	root, err := config.CacheDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(sketchDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(root, "arduino", "build", hex.EncodeToString(sum[:8])), nil
}

// Plan is what Preflight checked, for Deploy to build and flash.
type Plan struct {
	conn    *grpcclient.AgentConnection
	appID   string
	path    string
	profile string
	service string
	version *agentpb.GetAgentVersionResponse
	sketch  *sketch
}

// sketch is the project's sketch, checked on this machine alone.
type sketch struct {
	sourceDir string // the project's folder
	buildDir  string // sourceDir, or a staged copy when sketch.yaml needed defaults
	profile   string
	core      string
	layout    string
}

// prepare checks the sketch without a device: its profile, its core
// and whether this machine can compile it.
func prepare(ctx context.Context, cwd string, appCfg *appconfig.AppConfig, opts Options) (*sketch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sourceDir := filepath.Join(cwd, filepath.FromSlash(appCfg.MCU.Sketch))
	prepared, err := arduinotoolchain.PrepareSketch(sourceDir, appCfg.MCU.Profile)
	if err != nil {
		return nil, failure(InvalidSketch, "microcontroller sketch: %w", err)
	}
	layout, err := arduinotoolchain.LayoutForCore(prepared.Core)
	if err != nil {
		return nil, failure(InvalidSketch, "microcontroller sketch: %w", err)
	}
	checkHost := opts.CheckHost
	if checkHost == nil {
		checkHost = arduinotoolchain.CheckHost
	}
	if err := checkHost(ctx); err != nil {
		return nil, err
	}
	for _, n := range prepared.Notices {
		opts.report(Event{Stage: Notice, Message: n})
	}
	if !appCfg.HasEntitlement(appconfig.EntitlementArduinoBridge) && len(appCfg.Services) == 0 {
		opts.report(Event{Stage: Notice, Message: `this app has a sketch but no "arduino-bridge" entitlement, so it cannot talk to the sketch.`})
	}
	return &sketch{sourceDir: sourceDir, buildDir: prepared.Dir, profile: prepared.Profile, core: prepared.Core, layout: layout}, nil
}

// compile compiles the prepared sketch. Compiler errors name the
// project's files, not the staged copy.
func compile(ctx context.Context, appCfg *appconfig.AppConfig, sketch *sketch, opts Options) (*arduinotoolchain.Artifacts, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts.report(Event{Stage: Compiling, Sketch: appCfg.MCU.Sketch})
	compiler := opts.Compile
	if compiler == nil {
		compiler = compileSketch
	}
	artifacts, err := compiler(ctx, sketch.buildDir, sketch.profile, opts.output())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, failure(BuildFailed, "microcontroller sketch: %s", strings.ReplaceAll(err.Error(), sketch.buildDir, sketch.sourceDir))
	}
	if artifacts == nil {
		return nil, failure(BuildFailed, "microcontroller compiler returned no artifacts")
	}
	return artifacts, nil
}

// Build compiles the project's sketch without connecting to a device.
func Build(ctx context.Context, cwd string, appCfg *appconfig.AppConfig, opts Options) error {
	if appCfg == nil || appCfg.MCU == nil {
		return nil
	}
	sketch, err := prepare(ctx, cwd, appCfg, opts)
	if err != nil {
		return err
	}
	_, err = compile(ctx, appCfg, sketch, opts)
	return err
}

// Preflight refuses, before anything leaves this machine or is downloaded,
// a sketch the device cannot flash or a project the agent would refuse after
// the flash. It returns nil without wendy.json "mcu".
func Preflight(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, appCfg *appconfig.AppConfig, opts Options) (*Plan, error) {
	if appCfg == nil || appCfg.MCU == nil {
		return nil, nil
	}
	if len(opts.FleetDevices) > 0 {
		return nil, failure(TargetMismatch, "a project with a microcontroller sketch cannot be deployed to several devices in one run (%s): only the first would get the sketch; run it per device", strings.Join(opts.FleetDevices, ", "))
	}
	if conn == nil || conn.McuService == nil || conn.AgentService == nil {
		return nil, failure(TargetMismatch, "microcontroller deployment requires a connected agent with flash support")
	}
	version, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("querying the device before flashing its microcontroller: %w", err)
	}
	if err := checkMCUBoard(version); err != nil {
		return nil, err
	}
	sketch, err := prepare(ctx, cwd, appCfg, opts)
	if err != nil {
		return nil, err
	}
	if !mcuLayoutSupported(version, sketch.layout) {
		return nil, errMCUCoreUnsupported(sketch.core)
	}
	cfgs := []*appconfig.AppConfig{appCfg}
	if len(appCfg.Services) > 0 {
		services, err := projectcheck.ServiceSubset(appCfg.Services, opts.Service)
		if err != nil {
			return nil, err
		}
		for name, svc := range services {
			if svc == nil {
				return nil, failure(InvalidSketch, "service %q has no configuration", name)
			}
			cfgs = append(cfgs, &appconfig.AppConfig{AppID: appCfg.AppID, ServiceName: name, Entitlements: svc.Entitlements})
		}
	}
	if err := projectcheck.Entitlements(version, cfgs...); err != nil {
		return nil, err
	}
	// The deploy checks this again after the flash, and prints the warnings.
	if _, err := projectcheck.NetworkModes(version, opts.Target, cfgs...); err != nil {
		return nil, err
	}
	return &Plan{
		version: version,
		sketch:  sketch,
		conn:    conn,
		appID:   appCfg.AppID,
		path:    appCfg.MCU.Sketch,
		profile: appCfg.MCU.Profile,
		service: opts.Service,
	}, nil
}

// RejectForProvider stops a sketch on targets without a Wendy agent, which
// would otherwise deploy the rest of the project and drop it silently.
func RejectForProvider(appCfg *appconfig.AppConfig) error {
	if appCfg == nil || appCfg.MCU == nil {
		return nil
	}
	return errMCUNeedsUnoQ
}

func errMCUCoreUnsupported(core string) error {
	return failure(TargetMismatch, "this WendyOS can't flash Arduino core %s; update WendyOS", core)
}

// mcuSourceHash identifies what a compile would build: the sketch's files and profile.
func mcuSourceHash(sketchDir, profile string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", profile)
	err := filepath.WalkDir(sketchDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		sum, err := osimage.SHA256File(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sketchDir, path)
		fmt.Fprintf(h, "%s %s\n", sum, filepath.ToSlash(rel))
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// Deploy compiles and flashes the sketch Preflight checked. A watch
// session skips both, and the MCU reset, while the sketch is unchanged.
func Deploy(ctx context.Context, conn *grpcclient.AgentConnection, plan *Plan, appCfg *appconfig.AppConfig, opts Options) error {
	if plan == nil && (appCfg == nil || appCfg.MCU == nil) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if plan == nil || conn != plan.conn || plan.sketch == nil ||
		appCfg == nil || appCfg.MCU == nil || appCfg.AppID != plan.appID ||
		appCfg.MCU.Sketch != plan.path || appCfg.MCU.Profile != plan.profile ||
		opts.Service != plan.service || len(opts.FleetDevices) != 0 {
		return failure(TargetMismatch, "microcontroller deployment requires the device and sketch checked during preflight")
	}
	// Keyed by device, so a board swapped in at the same address is flashed.
	key := "mcu:" + projectcheck.DeviceFingerprintKey(plan.version) + "/" + appCfg.AppID
	source := ""
	if opts.Watch != nil {
		var err error
		if source, err = mcuSourceHash(plan.sketch.sourceDir, plan.sketch.profile); err != nil {
			return fmt.Errorf("microcontroller sketch: %w", err)
		}
		if opts.Watch.Matches(key, source) && ownerNow(ctx, conn) == appCfg.AppID {
			opts.report(Event{Stage: Unchanged})
			return nil
		}
	}
	artifacts, err := compile(ctx, appCfg, plan.sketch, opts)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !mcuLayoutSupported(plan.version, artifacts.Layout) {
		return errMCUCoreUnsupported(artifacts.CoreVersion)
	}
	spec, err := mcuSpec(appCfg.AppID, artifacts.Layout, artifacts.LoaderPath, artifacts.SketchPath)
	if err != nil {
		return err
	}
	// A failed or cancelled flash may still have changed the MCU: forget the last one first.
	if opts.Watch != nil {
		opts.Watch.Record(key, "")
	}
	opts.report(Event{Stage: Flashing})
	done, err := flashMCU(ctx, conn.McuService, spec, artifacts.LoaderPath, artifacts.SketchPath, opts.output())
	if err != nil {
		return err
	}
	if source != "" {
		opts.Watch.Record(key, source)
	}
	opts.report(Event{Stage: Completed, Result: done, AppID: appCfg.AppID})
	return nil
}

func checkMCUBoard(v *agentpb.GetAgentVersionResponse) error {
	for _, f := range v.GetFeatureset() {
		if strings.HasPrefix(f, mcuFeaturePrefix) {
			return nil
		}
	}
	if v.GetDeviceType() == projectcheck.ArduinoUnoQDeviceType {
		return failure(AgentUpdateRequired, "this board's WendyOS or agent can't flash the microcontroller yet; update both")
	}
	return errMCUNeedsUnoQ
}

func mcuLayoutSupported(v *agentpb.GetAgentVersionResponse, layout string) bool {
	return slices.Contains(v.GetFeatureset(), mcuFeaturePrefix+layout)
}

// ownerNow asks the device, not the session's cached answer: another
// deploy or a remove may have changed the chip since this session flashed it.
func ownerNow(ctx context.Context, conn *grpcclient.AgentConnection) string {
	v, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return ""
	}
	if slices.Contains(v.GetFeatureset(), ContentUnknownFeature) {
		return ""
	}
	return SketchOwner(v)
}

// SketchOwner returns the app whose sketch is on the device's chip, or "".
func SketchOwner(v *agentpb.GetAgentVersionResponse) string {
	for _, f := range v.GetFeatureset() {
		if owner, ok := strings.CutPrefix(f, OwnerPrefix); ok {
			return owner
		}
	}
	return ""
}
