package lanprobe

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Simulator distinguishes a non-enrolling discovery probe from explicit
// selection of a VM and its saved pin.
type Simulator struct {
	Forward func(name, addr string) string
	Dial    func(context.Context, string, string) (*grpcclient.AgentConnection, error, error)
	Enforce func(string, *grpcclient.AgentConnection) error
}

// NewSimulator uses the system VM store and noninteractive pin policy.
func NewSimulator() Simulator {
	d := agentdial.New()
	return Simulator{
		Forward: d.VMAgentForwardAddr,
		Dial: func(ctx context.Context, key, addr string) (*grpcclient.AgentConnection, error, error) {
			return d.DialTarget(ctx, d.NewTarget(key, addr))
		},
		Enforce: func(key string, conn *grpcclient.AgentConnection) error { return agentdial.EnforcePinAt(key, "", conn) },
	}
}

// Connect enforces the saved device identity before returning a VM connection.
func (s Simulator) Connect(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	// A reconnect passes conn.Addr, the mTLS forward; dial the plaintext
	// forward so the ladder never tries a port QEMU does not forward.
	addr = s.Forward(name, addr)
	conn, resp, err := s.Probe(ctx, name, addr)
	if err != nil {
		return nil, nil, err
	}
	if err := s.Enforce("vm:"+name, conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	conn.SimulatorName = name
	return conn, resp, nil
}

// Discovery honors existing pins through the ladder, but does not enroll a
// merely-listed VM into the user's device-pin config as a side effect of scan.
func (s Simulator) Probe(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	key := "vm:" + name
	conn, _, err := s.Dial(ctx, key, addr)
	if err != nil {
		return nil, nil, err
	}
	resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, resp, nil
}

// VMHostAddr maps a guest agent port onto the host side of a VM's forward.
// The forward maps host port onto the guest's plaintext port and port+1 onto
// its mTLS port, so a guest port shifts by the same delta to reach the host.
func VMHostAddr(hostPort, guestPort int) string {
	return fmt.Sprintf("127.0.0.1:%d", hostPort+guestPort-agentdial.DefaultPort)
}

// Hostname makes one bounded attempt to read the guest's hostname
// through the forward at port; "" when the agent is not answering yet.
func (s Simulator) Hostname(ctx context.Context, name string, port int) string {
	actx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	hostAddrFor := func(guestPort int) string { return VMHostAddr(port, guestPort) }
	if !AnyAgentPortAnswers(actx, hostAddrFor) {
		return ""
	}
	conn, resp, err := s.Probe(actx, name, hostAddrFor(agentdial.DefaultPort))
	if err != nil {
		return ""
	}
	defer conn.Close()
	return resp.GetHostname()
}

// SimulatorAuthenticationFailed identifies refusals that retrying cannot repair.
func SimulatorAuthenticationFailed(err error) bool {
	var orgMismatch agentdial.OrgMismatchDeviceError
	return errors.Is(err, agentdial.ErrDeviceIdentityRefused) ||
		errors.Is(err, agentdial.ErrTLSHandshakeRejected) ||
		errors.As(err, &orgMismatch) ||
		status.Code(err) == codes.Unauthenticated ||
		status.Code(err) == codes.PermissionDenied
}
