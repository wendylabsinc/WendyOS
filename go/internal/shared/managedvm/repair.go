package managedvm

import (
	"context"
	"fmt"
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// AgentRepair binds the host updater to a verified VM and its recorded
// architecture. The host must recheck ownership after downloading the
// artifact and use Reconnect for each new connection during verification.
type AgentRepair struct {
	Connection  *grpcclient.AgentConnection
	Info        *agentpb.GetAgentVersionResponse
	CheckTarget func() error
	Reconnect   func(context.Context) (*grpcclient.AgentConnection, error)
}

// UpdateAgent repairs an already running, locally owned robot VM. It never
// follows a device selector or accepts a caller-supplied host or binary.
func (s Service) UpdateAgent(ctx context.Context, name string) (*simulator.AgentUpdate, error) {
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store, err := s.Robots.Store()
	if err != nil {
		return nil, err
	}
	unlock, err := simulator.LockProvision(ctx, store, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("simulator %q has no robot profile", name)
	}
	runtime, err := RuntimeForKind(profile.Kind)
	if err != nil {
		return nil, err
	}
	meta, ok := store.ReadMeta(name)
	if !ok {
		return nil, fmt.Errorf("cannot verify guest architecture for simulator %q", name)
	}
	if !meta.Arch.Valid() {
		return nil, fmt.Errorf("simulator %q records guest architecture %q, which this version of wendy cannot update", name, meta.Arch)
	}
	arch := meta.GuestArch()
	statuses, err := s.Robots.Statuses()
	if err != nil {
		return nil, err
	}
	address := ""
	for _, status := range statuses {
		if status.Name == name && status.Running && status.State.NetMode == vm.NetUser {
			address = simulator.Address(status)
			break
		}
	}
	if address == "" {
		return nil, fmt.Errorf("simulator %q must be running before its agent can be updated", name)
	}

	connect := func(ctx context.Context) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		conn, info, err := s.adapters.ConnectAgent(ctx, name, address)
		if err != nil {
			return nil, nil, err
		}
		if err := verifySimulatorUpdateTarget(conn, info, name, arch); err != nil {
			conn.Close()
			return nil, nil, err
		}
		if _, err := MatchingVM(conn, s.Robots.Statuses); err != nil {
			conn.Close()
			return nil, nil, err
		}
		return conn, info, nil
	}
	conn, info, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	result := &simulator.AgentUpdate{Name: name, Device: "vm:" + name, Version: info.GetVersion()}
	if slices.Contains(info.GetFeatureset(), runtime.AgentFeature) {
		result.CapabilityVerified = true
		return result, nil
	}

	next, version, err := s.adapters.InstallAgent(ctx, AgentRepair{
		Connection: conn,
		Info:       info,
		CheckTarget: func() error {
			_, err := MatchingVM(conn, s.Robots.Statuses)
			return err
		},
		Reconnect: func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			// Refuse a reused forward before the dialer can enroll or probe a different guest.
			if _, err := MatchingVM(conn, s.Robots.Statuses); err != nil {
				return nil, err
			}
			fresh, _, err := connect(ctx)
			return fresh, err
		},
	})
	defer next.Close()
	if err != nil {
		return nil, err
	}
	if err := RequireCapability(ctx, next, profile.Kind); err != nil {
		return nil, fmt.Errorf("official agent %s was installed, but robot support is not available: %w", version, err)
	}
	result.Version, result.Updated, result.CapabilityVerified = version, true, true
	return result, nil
}

// verifySimulatorUpdateTarget requires the agent to be the named VM's, on the
// board and CPU architecture the VM was created with, before an agent built
// for that architecture is pushed to it.
func verifySimulatorUpdateTarget(conn *grpcclient.AgentConnection, info *agentpb.GetAgentVersionResponse, name string, arch vm.Arch) error {
	if arch == "" {
		arch = vm.ArchARM64
	}
	if conn == nil || conn.SimulatorName != name || !IsVM(info) ||
		info.GetDeviceType() != arch.BoardID() || info.GetCpuArchitecture() != string(arch) {
		return fmt.Errorf("agent update requires the verified WendyOS VM %q", name)
	}
	return nil
}
