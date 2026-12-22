package managedvm

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Waiter verifies the selected VM's identity during boot before recording its hostname.
type Waiter struct {
	Connect              func(context.Context, string, string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error)
	RecordHostname       func(string, string) error
	AuthenticationFailed func(error) bool
}

// Agent uses the guest's acceleration-specific wait budget without terminal output.
func (w Waiter) Agent(ctx context.Context, name, address string, _ bool) (*grpcclient.AgentConnection, error) {
	store, err := vm.NewStore()
	if err != nil {
		return nil, err
	}
	conn, err := w.Wait(ctx, name, address, nearby.BootTimeout(store.Status(name)))
	if err == nil || ctx.Err() != nil || w.AuthenticationFailed(err) {
		return conn, err
	}
	return nil, fmt.Errorf("%w: %w%s", ErrUnavailable, err, ConsoleTail(name))
}

// Wait polls addr until the guest agent answers or the budget
// expires; the budget is long because a cold boot under emulation is minutes.
//
// Readiness is a completed GetAgentVersion, not a dial: gRPC connects lazily,
// so dialling a still-booting guest succeeds and fails only on the first call.
func (w Waiter) Wait(ctx context.Context, name, addr string, budget time.Duration) (*grpcclient.AgentConnection, error) {
	deadline := time.Now().Add(budget)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, resp, err := w.Connect(waitCtx, name, addr)
		if err == nil {
			_ = w.RecordHostname(name, resp.GetHostname())
			return conn, nil
		}
		// An unreachable pinned endpoint is expected during boot. An explicit
		// authentication failure needs user action, not another boot retry.
		if w.AuthenticationFailed(err) {
			return nil, err
		}
		// Under emulation the budget is five minutes. Without this, a guest that
		// died on its first instruction is waited out in full.
		if !StillRunning(name) {
			return nil, fmt.Errorf("VM %q stopped while waiting for its agent", name)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the simulator did not answer on %s within %s: %w", addr, budget, err)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("the simulator did not answer on %s within %s: %w", addr, budget, err)
		case <-time.After(2 * time.Second):
		}
	}
}
