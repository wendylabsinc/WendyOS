package projectservices

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Remote owns a shared build-host session. Build is called concurrently for
// independent images. Close releases the builder, never the target connection.
type Remote interface {
	Build(ctx context.Context, dir, repo, dockerfile string, buildOut, logOut io.Writer) error
	Close() error
}

// Options connects the host's image delivery and routing to the service runner.
// No callback should prompt for input. Only RequireRegistryAuth is needed for a
// project made entirely of previously published Compose images.
type Options struct {
	RequireRegistryAuth func(context.Context, *grpcclient.AgentConnection) error
	RegistryPort        func(agentOS string) int
	PrepareVMAppPorts   func(context.Context, *grpcclient.AgentConnection, ...*appconfig.AppConfig) error
	AfterStart          func(context.Context, *grpcclient.AgentConnection, deploy.Request, string, *agentpb.AppContainer, ...*appconfig.AppConfig) (deploy.Receipt, error)

	Builder                   string
	MaxConcurrency            int
	BeforeBuild               func(context.Context, *agentpb.GetAgentVersionResponse) (context.Context, error)
	ResolveGPUArchForDirs     func(ctx context.Context, dirs []string, flagArch string, conn *grpcclient.AgentConnection) string
	DebugStagefileOptions     func(bool) []stagefile.Option
	FrameworkStagefileOptions func(*appconfig.FrameworksConfig) []stagefile.Option
	ApplyDeviceBuildArgHints  func(map[string]string, *agentpb.GetAgentVersionResponse)
	ResolveDockerfile         func(dir, requested string, interactive bool, gpuArch string, opts ...stagefile.Option) (string, error)
	PrepareDockerBuildFile    func(dir, dockerfile, gpuArch string, opts ...stagefile.Option) (string, error)
	BuildAndPushImageForAgent func(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, args map[string]string, cacheKey string, streamOutput, logOutput io.Writer) error

	// OpenRemote replaces the local image builder for a Wendy services map.
	// Compose supports different arguments per image and builds locally.
	OpenRemote func(ctx context.Context, conn *grpcclient.AgentConnection, platform string, args map[string]string) (Remote, error)
}

// Run deploys a Wendy services map or, when app is nil, a Compose project.
// It borrows the authenticated connection and never changes the active device.
// A build or agent validation failure leaves existing containers untouched.
// Once replacement begins, failures can leave a partially deployed group.
func Run(ctx context.Context, conn *grpcclient.AgentConnection, app *appconfig.AppConfig, req deploy.Request, opts Options) (*deploy.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil || conn.UnverifiedPlaintext() {
		return nil, errors.New("run requires an authenticated device session")
	}
	if req.ProjectPath == "" {
		return nil, errors.New("project path required")
	}
	if req.WaitReady || req.ReadinessTimeout != 0 {
		return nil, errors.New("readiness verification is not supported for service groups")
	}
	if app == nil && req.Service != "" {
		return nil, errors.New("service selection requires a Wendy services map")
	}
	if app == nil && opts.OpenRemote != nil {
		return nil, errors.New("Compose does not support a remote build host")
	}
	dir, err := filepath.Abs(req.ProjectPath)
	if err != nil {
		return nil, fmt.Errorf("resolving project path: %w", err)
	}
	req.ProjectPath = dir
	var plan *Plan
	if app == nil {
		plan, err = PlanCompose(dir, nil)
	} else {
		if err := app.Validate(); err != nil {
			return nil, err
		}
		plan, err = PlanServices(app, req.Service, nil)
	}
	if err != nil {
		return nil, err
	}
	if conn.ContainerService == nil {
		return nil, errors.New("deployment connection has no container service")
	}
	if _, ok := conn.CachedAgentVersion(); !ok && conn.AgentService == nil {
		return nil, errors.New("deployment connection has no agent service")
	}
	version, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("querying device version: %w", err)
	}
	configs := plan.OrderedConfigs()
	warnings, err := projectcheck.NetworkModes(version, conn.Host, configs...)
	if err != nil {
		return nil, err
	}
	if err := projectcheck.Entitlements(version, configs...); err != nil {
		return nil, err
	}
	if opts.RequireRegistryAuth == nil {
		return nil, errors.New("service deployment requires a registry authentication check")
	}
	if err := opts.RequireRegistryAuth(ctx, conn); err != nil {
		return nil, err
	}
	if opts.PrepareVMAppPorts != nil {
		if err := opts.PrepareVMAppPorts(ctx, conn, append([]*appconfig.AppConfig{plan.App}, configs...)...); err != nil {
			return nil, err
		}
	}
	out := req.Progress
	if out == nil {
		out = io.Discard
	}
	for _, warning := range plan.Warnings {
		fmt.Fprintf(out, "Warning: %s\n", warning)
	}
	for _, mode := range []string{"bridge", "mesh"} {
		if names := warnings.Legacy[mode]; len(names) > 0 {
			fmt.Fprintf(out, "Warning: deprecated network mode %q in %s\n", mode, strings.Join(names, ", "))
		}
	}
	if plan.Compose != nil {
		if ComposeAppLevelAgentHookDropped(plan.AppLifecycle) {
			fmt.Fprintln(out, "Warning: top-level hooks.postStart.agent is ignored for Compose. Declare the hook on a service.")
		}
		for _, name := range plan.Ordered {
			if fields := projectinput.UnsupportedComposeWarnings(plan.Compose.Services[name]); len(fields) > 0 {
				fmt.Fprintf(out, "Warning: service %q uses unsupported Compose fields (ignored by Wendy): %s\n", name, strings.Join(fields, ", "))
			}
		}
	}
	port, err := plan.deliver(ctx, conn, version, req, opts, out)
	if err != nil {
		return nil, err
	}

	// Freeze every request before validating, including on agents predating
	// ValidateContainer. No local error should surface halfway through a group.
	requests := make(map[string]*agentpb.CreateContainerRequest, len(plan.Ordered))
	restart := projectenv.RestartPolicy(app)
	for _, name := range plan.Ordered {
		request, err := plan.CreateRequest(name, port, restart)
		if err != nil {
			return nil, err
		}
		requests[name] = request
	}
	if err := ValidateBeforeReplace(ctx, conn.ContainerService, plan.Ordered, func(name string) (*agentpb.CreateContainerRequest, error) {
		return requests[name], nil
	}); err != nil {
		return nil, err
	}
	create := func(name string) error {
		fmt.Fprintf(out, "Creating service %s...\n", name)
		if _, err := deploy.Create(ctx, conn.ContainerService, requests[name], deploy.Creation{}); err != nil {
			return fmt.Errorf("creating container for service %s: %w", name, err)
		}
		return nil
	}
	if err := Activate(ctx, conn.ContainerService, plan.Ordered, plan.Configs, create, req.Start, func(name string) { fmt.Fprintf(out, "Service %s started.\n", name) }); err != nil {
		return nil, err
	}
	result := deploy.Receipt{App: plan.AppID, Status: "created", Readiness: "not_checked"}
	if req.Start {
		result.Status = "started"
		if opts.AfterStart != nil {
			result, err = opts.AfterStart(ctx, conn, req, plan.AppID, nil, plan.LifecycleConfigs(plan.Ordered)...)
			if err != nil && result.Status == "" {
				return nil, err
			}
		}
	}
	return &result, err
}

// deliver compiles build files serially because two services may share a
// context. Image builds can then run concurrently with distinct cache keys.
func (p *Plan) deliver(ctx context.Context, conn *grpcclient.AgentConnection, version *agentpb.GetAgentVersionResponse, req deploy.Request, opts Options, out io.Writer) (int, error) {
	jobs := make(map[string]Input)
	var dirs, names []string
	for _, name := range p.Ordered {
		input, err := p.BuildInput(req.ProjectPath, name)
		if err != nil {
			return 0, err
		}
		if input.Context == "" {
			continue
		}
		names = append(names, name)
		dirs = append(dirs, input.Context)
		jobs[name] = input
	}
	if len(jobs) == 0 {
		return 0, nil
	}
	if opts.RegistryPort == nil || opts.OpenRemote == nil && opts.BuildAndPushImageForAgent == nil {
		return 0, errors.New("service image delivery is unavailable")
	}
	agentOS, arch := version.GetOs(), version.GetCpuArchitecture()
	if arch == "" {
		arch = "arm64"
	}
	configured := ""
	if p.Compose == nil {
		configured = p.App.Platform
	}
	platform := projectinput.ResolvePlatform(configured, agentOS, arch)
	port := opts.RegistryPort(agentOS)
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid device registry port %d", port)
	}
	if opts.BeforeBuild != nil {
		var err error
		ctx, err = opts.BeforeBuild(ctx, version)
		if err != nil {
			return 0, err
		}
	}
	gpu := ""
	if opts.ResolveGPUArchForDirs != nil {
		gpu = opts.ResolveGPUArchForDirs(ctx, dirs, "", conn)
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		job := jobs[name]
		var sf []stagefile.Option
		if opts.DebugStagefileOptions != nil {
			sf = opts.DebugStagefileOptions(req.Debug)
		}
		if opts.FrameworkStagefileOptions != nil {
			sf = append(sf, opts.FrameworkStagefileOptions(p.Configs[name].Frameworks)...)
		}
		var err error
		if p.Compose != nil {
			if opts.PrepareDockerBuildFile == nil {
				return 0, errors.New("Compose build-file preparation is unavailable")
			}
			job.Dockerfile, err = opts.PrepareDockerBuildFile(job.Context, job.Dockerfile, gpu, sf...)
		} else {
			if opts.ResolveDockerfile == nil {
				return 0, errors.New("service build-file resolution is unavailable")
			}
			job.Dockerfile, err = opts.ResolveDockerfile(job.Context, "", false, gpu, sf...)
		}
		if err != nil {
			return 0, fmt.Errorf("service %s: %w", name, err)
		}
		job.Arguments = p.BuildArgs(version, req.Debug, job.Arguments, opts.ApplyDeviceBuildArgHints)
		jobs[name] = job
	}
	var remote Remote
	if opts.OpenRemote != nil {
		var err error
		remote, err = opts.OpenRemote(ctx, conn, platform, jobs[names[0]].Arguments)
		if err != nil {
			return 0, err
		}
		if remote == nil {
			return 0, errors.New("remote build host unavailable")
		}
		defer remote.Close()
	}
	work := func(name string) error {
		job := jobs[name]
		if remote != nil {
			defer projectcheck.InvalidateServiceFingerprint(p.AppID, name, projectcheck.DeviceFingerprintKey(version))
			return remote.Build(ctx, job.Context, job.Repository, job.Dockerfile, out, out)
		}
		return opts.BuildAndPushImageForAgent(ctx, conn, port, agentOS, opts.Builder, job.Context, job.Repository, platform, job.Dockerfile, job.Arguments, job.Repository, out, out)
	}
	return port, buildGroup(ctx, names, opts.MaxConcurrency, work)
}

// All in-flight builds finish before the remote session or borrowed agent can
// be released. No queued job begins once cancellation is observed.
func buildGroup(ctx context.Context, names []string, limit int, build func(string) error) error {
	queue := make(chan string, len(names))
	for _, name := range names {
		queue <- name
	}
	close(queue)
	failed := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range ResolveBuildConcurrency(len(names), limit) {
		wg.Go(func() {
			for name := range queue {
				if ctx.Err() != nil {
					return
				}
				if err := build(name); err != nil {
					mu.Lock()
					failed[name] = err
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return JoinServiceErrors(failed)
}
