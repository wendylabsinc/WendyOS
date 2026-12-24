package simulator

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

type RobotProfile = vm.RobotProfile
type Store = vm.Store
type Status = vm.Status

func NewStore() (*Store, error) { return vm.NewStore() }

// NewBackend supplies List, Create, Stop and Delete. The caller supplies the
// image provisioning policy and may set Start, Viewer and UpdateAgent separately.
func NewBackend(newStore func() (*Store, error), create func(context.Context, *Store, CreateOptions) (*Info, error)) Backend {
	return Backend{
		List: func(ctx context.Context) ([]Info, error) {
			store, err := newStore()
			if err != nil {
				return nil, err
			}
			names, err := store.List()
			if err != nil {
				return nil, err
			}
			items := make([]Info, 0, len(names))
			for _, name := range names {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				info, err := Inspect(store, name)
				if err != nil {
					items = append(items, Info{Name: name, Device: "vm:" + name, State: "unknown", Error: err.Error()})
					continue
				}
				items = append(items, *info)
			}
			return items, nil
		},
		Create: func(ctx context.Context, options CreateOptions) (*Info, error) {
			if err := options.Validate(); err != nil {
				return nil, err
			}
			store, err := newStore()
			if err != nil {
				return nil, err
			}
			if create == nil {
				return nil, fmt.Errorf("simulator creation is not configured")
			}
			return create(ctx, store, options)
		},
		Stop: func(ctx context.Context, name string, force bool, timeout time.Duration) (*Info, error) {
			if timeout < time.Second || timeout > 120*time.Second {
				return nil, fmt.Errorf("shutdown timeout must be between 1 and 120 seconds")
			}
			store, err := newStore()
			if err != nil {
				return nil, err
			}
			if _, err := Inspect(store, name); err != nil {
				return nil, err
			}
			if err := store.StopContext(ctx, name, force, timeout); err != nil {
				return nil, err
			}
			return Inspect(store, name)
		},
		Delete: func(ctx context.Context, name string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			store, err := newStore()
			if err != nil {
				return err
			}
			st, err := store.Status(name)
			if err != nil {
				return err
			}
			if !st.Exists {
				return fmt.Errorf("simulator %q: %w", name, os.ErrNotExist)
			}
			// Remove checks again under the lifecycle/run locks. A racing start
			// cannot cause this call to delete a live disk.
			return store.Remove(name)
		},
	}
}

func Inspect(store *Store, name string) (*Info, error) {
	st, err := store.Status(name)
	if err != nil {
		return nil, err
	}
	if !st.Exists {
		return nil, fmt.Errorf("simulator %q: %w", name, os.ErrNotExist)
	}
	info := &Info{
		Name: name, Device: "vm:" + name, State: StateLabel(st),
		Version: st.Meta.ImageVersion, Source: st.Meta.ImageSource,
		DiskBytes: st.Meta.DiskBytes, Address: Address(st),
	}
	if _, ok := store.ReadMeta(name); !ok {
		info.Error = "simulator metadata is unavailable; creation may still be in progress"
		info.State = "unknown"
		return info, nil
	}
	if vm.IsLiteProfile(st.Meta.Profile) {
		info.Profile = st.Meta.Profile
		return info, nil
	}
	info.Arch = string(st.Meta.GuestArch())
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		info.Error = err.Error()
	} else if exists {
		info.Profile = profile.Kind
	} else {
		info.Profile = "generic"
	}
	return info, nil
}

func StateLabel(st Status) string {
	switch {
	case !st.Running:
		return "stopped"
	case st.State.PID == 0:
		return "starting"
	default:
		return "running"
	}
}

// Address is where the guest agent answers, which only user-mode VMs forward.
// Address returns the forwarded agent address, or empty when the VM has
// none. Empty rather than a display dash: both callers that treat it as data
// had to recognise and undo the dash first.
func Address(st Status) string {
	if !st.Running || st.State.AgentPort == 0 {
		return ""
	}
	return fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort)
}
