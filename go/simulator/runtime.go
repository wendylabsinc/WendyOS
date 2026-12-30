package simulator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// RuntimeDeployment reconciles a managed robot on an already verified VM.
// The caller holds LockProvision and owns the agent connection and HTTP client.
// Use NewSandboxClient for local, redirect-free identity checks.
type RuntimeDeployment struct {
	Name                        string
	Profile                     RobotProfile
	Port                        int
	Client                      *http.Client
	Containers                  agentpb.WendyContainerServiceClient
	AppID, Version, RuntimeName string
	// Provision deploys the pinned runtime and returns after its start acknowledgement.
	Provision func(context.Context) error
}

// UnhealthyRuntimeError means a matching sandbox reported a runtime fault.
// Recovery needs an explicit restart to avoid resetting user state on connect.
type UnhealthyRuntimeError struct{ Detail string }

func (e *UnhealthyRuntimeError) Error() string { return "robot runtime is unhealthy: " + e.Detail }

// Reconcile reuses a matching sandbox, starts an installed version or provisions
// the runtime and waits for readiness. An explicit update always provisions.
// The result is true only after a new deployment passed its identity and readiness checks.
func (d RuntimeDeployment) Reconcile(ctx context.Context, update bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := vm.ValidName(d.Name); err != nil {
		return false, err
	}
	if err := d.Profile.Validate(); err != nil {
		return false, err
	}
	if d.Port <= 0 || d.Port > 65535 || d.Client == nil {
		return false, errors.New("managed robot requires a sandbox endpoint")
	}
	current, healthErr := ReadStatus(ctx, d.Client, d.Port)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if healthErr == nil && !update {
		if err := current.Matches(d.Name, d.Profile); err != nil {
			return false, err
		}
		// Pausing or lying down is user state. Preserve it on subsequent connections.
		if current.Healthy {
			return false, nil
		}
		return false, &UnhealthyRuntimeError{Detail: current.Error}
	}
	if d.Version == "" {
		return false, errors.New("managed robot requires a pinned version")
	}
	app, err := FindRuntimeContainer(ctx, d.Containers, d.AppID)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	provision := update || app == nil || app.GetAppVersion() != d.Version
	if provision {
		if d.Provision == nil {
			return false, errors.New("robot runtime provisioning is unavailable")
		}
		if err := d.Provision(ctx); err != nil {
			return false, err
		}
	} else if app.GetRunningState() != agentpb.AppRunningState_RUNNING {
		// A detached start only needs the acknowledgement. Cancel its output
		// stream immediately, without closing the caller's agent connection.
		startCtx, cancel := context.WithCancel(ctx)
		_, err := deploy.Start(startCtx, d.Containers, d.AppID)
		cancel()
		if err != nil {
			return false, fmt.Errorf("starting managed %s runtime: %w", d.RuntimeName, err)
		}
	}
	if err := WaitForRuntime(ctx, d.Client, d.Name, d.Port, d.Profile); err != nil {
		return false, err
	}
	return provision, nil
}

// WaitForRuntime checks identity before accepting live health and readiness.
func WaitForRuntime(ctx context.Context, client *http.Client, name string, port int, profile RobotProfile) error {
	if client == nil {
		return errors.New("sandbox client is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := ReadStatus(ctx, client, port)
		if err == nil {
			if err = state.Matches(name, profile); err != nil {
				return err
			}
			if state.Healthy && state.Ready {
				return nil
			}
			if state.Error != "" {
				return fmt.Errorf("robot runtime failed: %s", state.Error)
			}
			last = fmt.Errorf("robot is %s (ready=%t)", state.Mode, state.Ready)
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for robot readiness: %w (%v)", ctx.Err(), last)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// LockProvision acquires a per-VM lock separate from the VM lifecycle lock: long container
// builds must not stop a user from shutting down QEMU. Every endpoint is
// revalidated against the named VM immediately before deployment.
func LockProvision(ctx context.Context, store *Store, name string) (func(), error) {
	if store == nil {
		return nil, errors.New("VM store is required")
	}
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	path := filepath.Join(store.Dir(name), "robot-provision.lock")
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("robot provision lock is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, f.Close())
		}
		ok, err := flock.TryLock(f)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		if ok {
			return func() { _ = flock.Unlock(f); _ = f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// FindRuntimeContainer reads a complete inventory before accepting a match.
func FindRuntimeContainer(ctx context.Context, containers agentpb.WendyContainerServiceClient, appID string) (*agentpb.AppContainer, error) {
	if containers == nil || appID == "" {
		return nil, errors.New("managed robot requires a container service and app ID")
	}
	stream, err := containers.ListContainers(ctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	var found *agentpb.AppContainer
	for {
		response, err := stream.Recv()
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading managed robot container: %w", err)
		}
		if c := response.GetContainer(); c != nil && c.GetAppName() == appID {
			found = c
		}
	}
}
