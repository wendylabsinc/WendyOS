package managedvm

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// Adapters supplies platform-specific image, firmware and VM operations.
// Boot returns the forwarded endpoint and whether it started a VM.
// Agent returns a verified connection to that VM, owned by the service.
type Adapters struct {
	Deploy       func(context.Context, *grpcclient.AgentConnection, Project) error
	Create       func(context.Context, *vm.Store, simulator.CreateOptions) (*simulator.Info, error)
	Boot         func(context.Context, string) (string, bool, error)
	Agent        func(context.Context, string, string, bool) (*grpcclient.AgentConnection, error)
	Lite         func(context.Context, string, string) (*models.ExternalDevice, error)
	Hostname     func(context.Context, string, int) string
	ConnectAgent func(context.Context, string, string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error)
	// InstallAgent returns the final connection to close even if verification failed.
	InstallAgent func(context.Context, AgentRepair) (*grpcclient.AgentConnection, string, error)
}

// Service shares the local VM registry across creation, boot, inspection
// and robot updates. NewService omits terminal prompts and browser launches.
type Service struct {
	Robots   Robots
	adapters Adapters
}

// Reuse one HTTP transport across short-lived host services.
var sandboxClient = simulator.NewSandboxClient()

// NewService uses the local registry and a loopback-only sandbox client.
func NewService(a Adapters) Service {
	return Service{
		Robots: Robots{
			Store: vm.NewStore, Statuses: pintarget.Statuses,
			SandboxPort: (*vm.Store).EnsureRobotSandboxPort,
			Client:      sandboxClient, Deploy: a.Deploy,
		},
		adapters: a,
	}
}

// Backend exposes local operations to both native and embedded tool clients.
func (s Service) Backend() simulator.Backend {
	b := simulator.NewBackend(s.Robots.Store, s.adapters.Create)
	b.Start = s.Start
	b.UpdateAgent = s.UpdateAgent
	b.Viewer = s.Viewer
	return b
}

// VerifySource checks the pin before boot. Generic and Lite machines are
// eligible for ordinary start, never for robot-specific operations.
func (s Service) VerifySource(name string, requireRobot bool) (*vm.Store, error) {
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	store, err := s.Robots.Store()
	if err != nil {
		return nil, err
	}
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		if requireRobot {
			return nil, vm.ErrRobotProfileMissing
		}
		return store, nil
	}
	if err := ValidateSource(name, profile); err != nil {
		return nil, err
	}
	return store, nil
}

// Start checks pinned robot sources before boot and again under the
// provisioning lock. No interactive upgrade can run on this path.
func (s Service) Start(ctx context.Context, name string) (*simulator.Info, error) {
	store, picked, err := s.connect(ctx, name)
	if err != nil {
		return nil, err
	}
	defer picked.Close()
	return simulator.Inspect(store, name)
}

// Connect opens a local agent route or resolves a Lite simulator. The caller
// owns the resulting selection. No creation or upgrade is implicit.
func (s Service) Connect(ctx context.Context, name string) (*agentroute.Selection, error) {
	_, picked, err := s.connect(ctx, name)
	return picked, err
}

// Hostname asks a running VM for its hostname without booting or enrolling it.
func (s Service) Hostname(ctx context.Context, name string, port int) string {
	if vm.ValidName(name) != nil || ctx.Err() != nil || s.adapters.Hostname == nil {
		return ""
	}
	return s.adapters.Hostname(ctx, name, port)
}

func (s Service) connect(ctx context.Context, name string) (*vm.Store, *agentroute.Selection, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	store, err := s.VerifySource(name, false)
	if err != nil {
		return nil, nil, err
	}
	address, booting, err := s.adapters.Boot(ctx, name)
	if err != nil {
		return nil, nil, err
	}

	id := "vm:" + name
	if meta, ok := store.ReadMeta(name); ok && vm.IsLiteProfile(meta.Profile) {
		lite, err := s.adapters.Lite(ctx, name, address)
		if err != nil {
			return nil, nil, err
		}
		return store, &agentroute.Selection{Lite: lite, Selector: id}, nil
	}
	conn, err := s.agent(ctx, name, address, booting)
	if err != nil {
		return nil, nil, err
	}
	if err := s.Robots.Reconcile(ctx, conn, false); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return store, &agentroute.Selection{Agent: conn, PinKey: id, Selector: id}, nil
}

func (s Service) agent(ctx context.Context, name, address string, booting bool) (*grpcclient.AgentConnection, error) {
	conn, err := s.adapters.Agent(ctx, name, address, booting)
	if err != nil {
		return nil, err
	}
	if conn == nil || conn.SimulatorName != name {
		if conn != nil {
			conn.Close()
		}
		return nil, fmt.Errorf("expected an agent for simulator %q", name)
	}
	return conn, nil
}

// UpdateRuntime is the only operation allowed to replace a pinned runtime.
func (s Service) UpdateRuntime(ctx context.Context, name string) error {
	return s.withRobot(ctx, name, true)
}

// RestartRuntime restarts the installed version without changing the pin.
func (s Service) RestartRuntime(ctx context.Context, name string) error {
	return s.withRobot(ctx, name, false)
}

func (s Service) withRobot(ctx context.Context, name string, update bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if update {
		if err := vm.ValidName(name); err != nil {
			return err
		}
		store, err := s.Robots.Store()
		if err != nil {
			return err
		}
		if _, exists, err := store.ReadRobotProfile(name); err != nil {
			return err
		} else if !exists {
			return vm.ErrRobotProfileMissing
		}
	} else if _, err := s.VerifySource(name, true); err != nil {
		return err
	}
	address, booting, err := s.adapters.Boot(ctx, name)
	if err != nil {
		return err
	}
	conn, err := s.agent(ctx, name, address, booting)
	if err != nil {
		return err
	}
	defer conn.Close()
	if update {
		return s.Robots.Reconcile(ctx, conn, true)
	}
	return s.Robots.Restart(ctx, conn)
}

// Viewer only reports a sandbox after matching its identity to the local VM.
func (s Service) Viewer(ctx context.Context, name string) (*simulator.Viewer, error) {
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	_, profile, port, err := simulator.Endpoint(ctx, s.Robots.Store, name)
	if err != nil {
		return nil, err
	}
	state, err := simulator.ReadStatus(ctx, s.Robots.Client, port)
	if err != nil {
		return nil, err
	}
	if err := state.Matches(name, profile); err != nil {
		return nil, err
	}
	return &simulator.Viewer{Name: name, Profile: profile.Kind, URL: simulator.URL(port), Ready: state.Ready, Healthy: state.Healthy, Mode: state.Mode}, nil
}

// Recovery identifies a repair by error type, independent of presentation.
type Recovery int

const (
	NoRecovery Recovery = iota
	UpdateRuntime
	UpdateAgent
)

func RecoveryFor(err error) Recovery {
	var source *SourceMismatchError
	if errors.As(err, &source) {
		return UpdateRuntime
	}
	var agent *AgentCapabilityError
	if errors.As(err, &agent) {
		return UpdateAgent
	}
	return NoRecovery
}
