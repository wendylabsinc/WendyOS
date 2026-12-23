// Package projectrun deploys an approved local project on a caller-selected
// agent. The caller controls the project directory, credentials and approval.
package projectrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/mcudeploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/nativebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectactivate"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectload"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectports"
	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Runner borrows the target connection for each operation. Only an explicit
// remote build host needs Connect, which must return an owned connection.
type Runner struct{ Connect remotehost.Connect }

type operation struct {
	Runner
	*projectload.Project
	target                      *grpcclient.AgentConnection
	req                         deploy.Request
	version                     *agentpb.GetAgentVersionResponse
	builder                     *imagebuild.Builder
	builderName, platform, file string
	environment                 []string
	restart                     *agentpb.RestartPolicy
	args                        map[string]string
}

func begin(ctx context.Context, conn *grpcclient.AgentConnection, req deploy.Request) (*operation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil || conn.UnverifiedPlaintext() {
		return nil, errors.New("run requires an authenticated device session")
	}
	if strings.TrimSpace(req.ProjectPath) == "" {
		return nil, errors.New("project path required")
	}
	if !req.Start && req.WaitReady {
		return nil, errors.New("cannot wait for readiness without starting the app")
	}
	if t := req.ReadinessTimeout; t != 0 && (!req.WaitReady || t < time.Second || t > time.Hour || t%time.Second != 0) {
		return nil, errors.New("a readiness timeout requires a readiness check and a whole number of seconds between 1 and 3600")
	}
	if conn.ContainerService == nil {
		return nil, errors.New("deployment connection has no container service")
	}
	if _, ok := conn.CachedAgentVersion(); !ok && conn.AgentService == nil {
		return nil, errors.New("deployment connection has no agent service")
	}
	if req.Progress == nil {
		req.Progress = io.Discard
	}
	b := imagebuild.New()
	b.Notice = func(format string, values ...any) { fmt.Fprintf(req.Progress, format+"\n", values...) }
	b.Log = b.Notice
	if conn.CertInfo != nil {
		b.Certificate = func() *config.CertificateInfo { return conn.CertInfo }
	}
	return &operation{target: conn, req: req, builder: b}, nil
}

// runError preserves typed causes for callers that must distinguish a
// preflight refusal from a failure after the device may have changed.
type runError struct{ error }

func (e runError) Unwrap() error { return e.error }
func (e runError) RunErrorClass() string {
	var mismatch *projectcheck.Mismatch
	switch {
	case errors.Is(e.error, buildpreflight.ErrDiskSpaceLow):
		return "disk_full"
	case errors.Is(e.error, buildpreflight.ErrBuildxMissing):
		return "builder_unavailable"
	case errors.As(e.error, &mismatch):
		return "project_target_mismatch"
	default:
		return deviceconnect.ConnectionErrorClass(e.error)
	}
}

// Run loads a trusted project, builds it when needed, and returns its
// deployment receipt. A readiness failure can return both a receipt and an
// error. Cancelling a run leaves the caller's session open.
func (r Runner) Run(ctx context.Context, conn *grpcclient.AgentConnection, req deploy.Request) (receipt *deploy.Receipt, err error) {
	defer func() {
		if err != nil {
			err = runError{err}
		}
	}()
	op, err := begin(ctx, conn, req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	op.Runner = r
	op.Project, err = projectload.Load(ctx, req)
	if err != nil {
		return nil, err
	}
	op.req.ProjectPath = op.Dir
	for _, warning := range op.Warnings {
		op.builder.Notice("%s", warning)
	}
	if op.Type == "compose" {
		return op.services(ctx)
	}
	return op.deploy(ctx, false)
}

// DeployRuntime provisions a verified simulator project. The simulator
// service already owns its ports, runtime identity and readiness checks.
func DeployRuntime(ctx context.Context, conn *grpcclient.AgentConnection, p managedvm.Project) error {
	req := deploy.Request{Start: true, BuildType: "docker", ProjectPath: p.Source}
	op, err := begin(ctx, conn, req)
	if err != nil {
		return err
	}
	if p.Config == nil {
		return errors.New("missing simulator project configuration")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	op.Project = &projectload.Project{Dir: p.Source, Type: "docker", Config: p.Config}
	op.file, op.builderName = "Dockerfile", "docker"
	op.environment = p.Environment
	_, err = op.deploy(ctx, true)
	return err
}

func (op *operation) deploy(ctx context.Context, runtime bool) (*deploy.Receipt, error) {
	conn, cfg, req := op.target, op.Config, op.req
	ports := projectports.Policy{}
	if err := ports.PreflightHostPorts(ctx, conn, cfg); err != nil {
		return nil, err
	}
	opts := mcudeploy.Options{Target: conn.Addr, Service: req.Service, Output: req.Progress}
	plan, err := mcudeploy.Preflight(ctx, conn, op.Dir, cfg, opts)
	if err != nil {
		return nil, err
	}
	if err := mcudeploy.Deploy(ctx, conn, plan, cfg, opts); err != nil {
		return nil, err
	}
	if !runtime {
		cfg, err = ports.PrepareRobotAppConfig(conn, cfg, nil)
		if err != nil {
			return nil, err
		}
		op.Config = cfg
		if len(cfg.Services) > 0 {
			return op.services(ctx)
		}
		if err := ports.PrepareVMAppPorts(ctx, conn, cfg); err != nil {
			return nil, err
		}
	}
	version, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("querying device version: %w", err)
	}
	if err := projectcheck.Entitlements(version, cfg); err != nil {
		return nil, err
	}
	if _, err := projectcheck.NetworkModes(version, conn.Addr, cfg); err != nil {
		return nil, err
	}
	op.version = version
	arch := version.GetCpuArchitecture()
	if arch == "" {
		arch = "arm64"
	}
	op.platform = projectinput.ResolvePlatform(cfg.Platform, version.GetOs(), arch)
	op.environment = projectenv.Merge(projectenv.Resolve(cfg), op.environment)
	op.restart = projectenv.RestartPolicy(cfg)
	if runtime {
		op.restart.Mode = agentpb.RestartPolicyMode_UNLESS_STOPPED
	}
	swift := op.Type == "swift" && (projectinput.NormalizeBuildType(req.BuildType) == "swift" || !projectinput.HasContainerBuildFile(op.Dir))
	if op.Type == "native-process" || op.Type == "xcode" || swift || cfg.Run != nil && cfg.Run.Command != "" {
		if err := projectload.CheckBuildHost(op.BuildHost, "host-built projects"); err != nil {
			return nil, err
		}
		if swift && !strings.EqualFold(strings.Split(op.platform, "/")[0], "darwin") {
			return op.swift(ctx, arch)
		}
		create, err := nativebuild.Prepare(ctx, conn, cfg, req)
		if err != nil {
			return nil, err
		}
		return projectactivate.Create(ctx, conn, cfg, req, create)
	}
	if err := op.prepareImage(ctx); err != nil {
		return nil, err
	}
	return op.deliver(ctx)
}
