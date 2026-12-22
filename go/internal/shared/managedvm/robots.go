package managedvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// Robots owns the shared lifecycle policy. Each operation uses the supplied
// VM registry and verifies the live target before modifying a container.
type Robots struct {
	Store       func() (*vm.Store, error)
	Statuses    func() ([]vm.Status, error)
	SandboxPort func(*vm.Store, context.Context, string) (int, error)
	Client      *http.Client
	Deploy      func(context.Context, *grpcclient.AgentConnection, Project) error
	// Ready runs only after a successful deployment or explicit restart.
	Ready func(ctx context.Context, name, runtime, url string, restarted bool)
}

// Project is a verified, materialized runtime ready for the host build service.
type Project struct {
	RuntimeName, Source string
	Config              *appconfig.AppConfig
	Environment         []string
}

// MatchingVM ties a full agent endpoint, including its port, to the live VM record.
// A loopback connection alone could be a native agent or another tunnel.
func MatchingVM(conn *grpcclient.AgentConnection, statusesFn func() ([]vm.Status, error)) (string, error) {
	if conn == nil {
		return "", nil
	}
	// A named VM never becomes an ordinary localhost device just because it
	// stopped during a build. Also refuse a reused endpoint owned by another
	// VM, instead of redirecting a push or port forward to that new owner.
	named := conn.SimulatorName
	if named == "" && conn.Reconnect != nil {
		return "", nil
	}
	host, portString, err := net.SplitHostPort(conn.Addr)
	if err != nil || host != "127.0.0.1" {
		if named != "" {
			return "", fmt.Errorf("VM %q has an invalid agent endpoint %q", named, conn.Addr)
		}
		return "", nil
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		if named != "" {
			return "", fmt.Errorf("VM %q has an invalid agent endpoint %q", named, conn.Addr)
		}
		return "", nil
	}
	statuses, err := statusesFn()
	if err != nil {
		return "", err
	}
	for _, st := range statuses {
		if named != "" && st.Name != named {
			continue
		}
		if st.Running && st.State.NetMode == vm.NetUser && st.State.AgentPort != 0 &&
			(port == st.State.AgentPort || port == st.State.AgentPort+1) {
			return st.Name, nil
		}
	}
	if named != "" {
		return "", fmt.Errorf("VM %q is no longer running at %s; reconnect to vm:%s before deploying", named, conn.Addr, named)
	}
	return "", nil
}

// ValidateResources checks ownership and the resources of the running guest.
func (r Robots) ValidateResources(conn *grpcclient.AgentConnection, profile vm.RobotProfile) error {
	name, err := MatchingVM(conn, r.Statuses)
	if err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("managed robot requires a verified running VM")
	}
	statuses, err := r.Statuses()
	if err != nil {
		return err
	}
	for _, status := range statuses {
		if status.Name != name || !status.Running {
			continue
		}
		if status.State.CPUs >= profile.CPUs && status.State.MemoryMiB >= profile.MemoryMiB {
			return nil
		}
		return fmt.Errorf("VM %q is running with %d CPUs and %d MiB; its %s profile requires at least %d CPUs and %d MiB. "+
			"Run 'wendy vm stop %s', then 'wendy vm robot start %s' to apply the profile's resources",
			name, status.State.CPUs, status.State.MemoryMiB, profile.Kind, profile.CPUs, profile.MemoryMiB, name, name)
	}
	return fmt.Errorf("VM %q stopped while checking robot resources; reconnect to vm:%s", name, name)
}

// Reconcile leaves an unconfigured VM alone. Only an explicit update
// replaces the pinned runtime source and policy.
func (r Robots) Reconcile(ctx context.Context, conn *grpcclient.AgentConnection, update bool) error {
	if conn == nil || conn.SimulatorName == "" {
		return nil
	}
	name := conn.SimulatorName
	store, err := r.Store()
	if err != nil {
		return err
	}
	if _, exists, err := store.ReadRobotProfile(name); err != nil {
		return err
	} else if !exists {
		return nil
	}
	unlock, err := simulator.LockProvision(ctx, store, name)
	if err != nil {
		return err
	}
	defer unlock()
	return r.reconcileLocked(ctx, conn, store, update)
}

// Caller holds the provisioning lock. Explicit restart can use this when the
// runtime is absent without recursively taking the same lock.
func (r Robots) reconcileLocked(ctx context.Context, conn *grpcclient.AgentConnection, store *vm.Store, update bool) error {
	name := conn.SimulatorName
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return err
	}
	if !exists {
		return vm.ErrRobotProfileMissing
	}
	runtime, err := RuntimeForKind(profile.Kind)
	if err != nil {
		return err
	}
	if !update {
		if err := runtime.validateSource(name, profile); err != nil {
			return err
		}
	}
	if err := r.ValidateResources(conn, profile); err != nil {
		return err
	}
	if err := RequireCapability(ctx, conn, profile.Kind); err != nil {
		return err
	}
	if update {
		// Do not replace a pin for an unverified target or overwrite an edit
		// made while checking the running guest.
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := MatchingVM(conn, r.Statuses); err != nil {
			return err
		}
		if err := store.UpdateRobotProfile(name, func(p *vm.RobotProfile) error {
			if *p != profile {
				return fmt.Errorf("VM %q profile changed during verification; retry the runtime update", name)
			}
			p.SourceDigest, p.PolicyBundle, p.RuntimeDigest = runtime.SourceDigest(), runtime.PolicyBundle, ""
			profile = *p
			return nil
		}); err != nil {
			return err
		}
	}
	port, err := r.SandboxPort(store, ctx, name)
	if err != nil {
		return err
	}
	deployment := simulator.RuntimeDeployment{
		Name: name, Profile: profile, Port: port, Client: r.Client,
		Containers: conn.ContainerService, AppID: runtime.AppID, Version: AppVersion(profile), RuntimeName: runtime.Name,
		Provision: func(ctx context.Context) error {
			cache, err := config.CacheDir()
			if err != nil {
				return err
			}
			source, err := runtime.materialize(filepath.Join(cache, "simulator"))
			if err != nil {
				return err
			}
			cfg, err := appconfig.LoadFromFile(filepath.Join(source, "wendy.json"))
			if err != nil {
				return err
			}
			if cfg.AppID != runtime.AppID {
				return fmt.Errorf("embedded %s manifest has an unexpected app ID", runtime.Name)
			}
			cfg.Version = AppVersion(profile)
			cfg.Readiness, cfg.Hooks = nil, nil // This runtime uses its own mapped HTTP identity/readiness check.
			if _, err := MatchingVM(conn, r.Statuses); err != nil {
				return err
			}
			if r.Deploy == nil {
				return errors.New("robot runtime provisioning is unavailable")
			}
			err = r.Deploy(ctx, conn, Project{RuntimeName: runtime.Name, Source: source, Config: cfg, Environment: runtime.Environment(name, profile)})
			if err != nil {
				return fmt.Errorf("provisioning %s runtime: %w", runtime.Name, err)
			}

			return nil
		},
	}
	provisioned, err := deployment.Reconcile(ctx, update)
	var unhealthy *simulator.UnhealthyRuntimeError
	if errors.As(err, &unhealthy) {
		return fmt.Errorf("%w; inspect 'wendy vm robot status %s' or recover with 'wendy vm robot restart %s'", err, name, name)
	}
	if err != nil || !provisioned {
		return err
	}
	if r.Ready != nil {
		r.Ready(ctx, name, runtime.Name, simulator.URL(port), false)
	}
	return nil
}

// Restart reuses the verified installed runtime or provisions the pinned
// version if absent. The caller owns conn for the entire operation.
func (r Robots) Restart(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if conn == nil || conn.SimulatorName == "" {
		return fmt.Errorf("managed robot restart requires a named simulator")
	}
	name := conn.SimulatorName
	store, err := r.Store()
	if err != nil {
		return err
	}
	unlock, err := simulator.LockProvision(ctx, store, name)
	if err != nil {
		return err
	}
	defer unlock()
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return err
	}
	if !exists {
		return vm.ErrRobotProfileMissing
	}
	runtime, err := RuntimeForKind(profile.Kind)
	if err != nil {
		return err
	}
	if err := runtime.validateSource(name, profile); err != nil {
		return err
	}
	if err := r.ValidateResources(conn, profile); err != nil {
		return err
	}
	if err := RequireCapability(ctx, conn, profile.Kind); err != nil {
		return err
	}
	app, err := simulator.FindRuntimeContainer(ctx, conn.ContainerService, runtime.AppID)
	if err != nil {
		return err
	}
	if app == nil {
		return r.reconcileLocked(ctx, conn, store, false)
	}
	if app.GetAppVersion() != AppVersion(profile) {
		return fmt.Errorf("managed robot app version %q does not match the pinned profile; use 'wendy vm robot update %s'", app.GetAppVersion(), name)
	}
	port, err := r.SandboxPort(store, ctx, name)
	if err != nil {
		return err
	}
	// A failed worker may leave HTTP responding. It still has to identify this
	// exact managed runtime before restart can stop it. An unavailable endpoint
	// is recoverable once the agent verifies the app ID and pinned version.
	if state, err := simulator.ReadStatus(ctx, r.Client, port); err == nil {
		if err := state.Matches(name, profile); err != nil {
			return err
		}
	}
	if _, err := MatchingVM(conn, r.Statuses); err != nil {
		return err
	}
	if _, err := conn.ContainerService.StopContainer(ctx, &agentpb.StopContainerRequest{AppName: runtime.AppID}); err != nil {
		return fmt.Errorf("stopping managed %s runtime for restart: %w", runtime.Name, err)
	}
	if _, err := MatchingVM(conn, r.Statuses); err != nil {
		return err
	}
	stream, err := conn.ContainerService.StartContainer(ctx, &agentpb.StartContainerRequest{
		AppName: runtime.AppID, RestartPolicy: &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_UNLESS_STOPPED},
	})
	if err != nil {
		return fmt.Errorf("restarting managed %s runtime: %w", runtime.Name, err)
	}
	if err := containerops.AwaitStarted(stream); err != nil {
		return err
	}
	if err := simulator.WaitForRuntime(ctx, r.Client, name, port, profile); err != nil {
		return err
	}
	if r.Ready != nil {
		r.Ready(ctx, name, runtime.Name, simulator.URL(port), true)
	}
	return nil
}
