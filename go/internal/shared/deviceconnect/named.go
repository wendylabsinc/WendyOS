package deviceconnect

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// Routes keeps selector precedence identical for SDK handles and CLI selections.
// The latter may also carry command-specific provider state and setup consent.
type Routes[T any] struct {
	Private        func(context.Context, string) (T, bool, error)
	BLE            func(context.Context, string) (models.ExternalDevice, bool, error)
	Lite           func(string, models.ExternalDevice) T
	Mesh           func(context.Context, string) (T, error)
	Cloud          func(context.Context, cloudsession.Selector) (T, error)
	Simulator      func(context.Context, string) (T, error)
	SimulatorError func(error) error
	Directory      func(context.Context) (sessionbroker.OperatorDirectory, error)
	Reserved       func(string) bool
}

// MeshName resolves an optional bare name. A claimed but invalid or ambiguous
// entry must never fall back to a different device via DNS.
func (r Routes[T]) MeshName(ctx context.Context, name string) (T, bool, error) {
	var zero T
	// Built-in providers are always available. Hosts with a provider registry
	// supply its availability check for optional providers.
	if name == "local" || name == "wendy-lite" || (r.Reserved != nil && r.Reserved(name)) {
		return zero, false, nil
	}
	selector, matched, err := meshconnect.ResolveName(ctx, name, r.Directory)
	if err != nil || !matched {
		return zero, matched, err
	}
	picked, err := r.Mesh(ctx, selector)
	return picked, true, err
}

// Named returns matched=true even on malformed selectors. Only a clean miss
// may continue to a direct agent connection.
func (r Routes[T]) Named(ctx context.Context, device string) (T, bool, error) {
	var zero T
	if selected, matched, err := r.Private(ctx, device); matched || err != nil {
		return selected, true, err
	}
	if external, matched, err := r.BLE(ctx, device); matched || err != nil {
		if err != nil {
			return zero, true, err
		}
		return r.Lite(device, external), true, nil
	}
	if strings.HasPrefix(device, "mesh:") && !strings.HasPrefix(device, "mesh://") {
		name := strings.TrimPrefix(device, "mesh:")
		picked, matched, err := r.MeshName(ctx, name)
		if !matched {
			return zero, true, fmt.Errorf("mesh device %q is not reachable", name)
		}
		return picked, true, err
	}
	if _, matched, err := sessionbroker.ParseMeshSelector(device); matched {
		if err != nil {
			return zero, true, err
		}
		picked, err := r.Mesh(ctx, device)
		return picked, true, err
	}
	if selector, matched, err := cloudsession.ParseSelector(device); matched {
		if err != nil {
			return zero, true, err
		}
		picked, err := r.Cloud(ctx, selector)
		return picked, true, err
	}
	if name, matched, err := pintarget.SimulatorName(device); matched || err != nil {
		if err != nil {
			if r.SimulatorError != nil {
				err = r.SimulatorError(err)
			}
			return zero, true, err
		}
		if r.Simulator == nil {
			return zero, true, errors.New("local simulators are unavailable on this platform")
		}
		picked, err := r.Simulator(ctx, name)
		return picked, true, err
	}
	return r.MeshName(ctx, device)
}
