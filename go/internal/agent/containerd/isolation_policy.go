package containerd

import (
	"context"
	"fmt"
	"path"
	"slices"

	containerdclient "github.com/containerd/containerd/v2/client"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// refreshIsolationPolicy brings a saved spec's host binds and seccomp filter in
// line with what the oci package gives a new container. A container outlives
// the agent that made it, so without this an app keeps its earlier isolation
// until someone redeploys it. It changes the next task only.
func refreshIsolationPolicy(spec *specs.Spec, cfg *appconfig.AppConfig) bool {
	// CDI refresh is optional and CSV has no refresh. Enforce the same source
	// policy even without a current vendor file. Audio mounts individual sockets.
	before := len(spec.Mounts)
	spec.Mounts = slices.DeleteFunc(spec.Mounts, func(m specs.Mount) bool {
		if m.Type != "bind" || localoci.VendorMountAllowed(m.Source) {
			return false
		}
		if !cfg.HasEntitlement(appconfig.EntitlementAudio) {
			return true
		}
		switch m.Destination {
		case "/run/pipewire/pipewire-0":
			ok, _ := path.Match("/run/user/*/pipewire-0", m.Source)
			return !ok
		case "/run/pipewire/pulse-native":
			ok, _ := path.Match("/run/user/*/pulse/native", m.Source)
			return !ok
		}
		return true
	})
	changed := before != len(spec.Mounts)
	for i := range spec.Mounts {
		m := &spec.Mounts[i]
		if m.Type != "bind" {
			continue
		}
		if m.Source == localoci.NANControlSocketHostPath {
			// nan: the agent's filtered socket in place of wpa_supplicant's own.
			// The relay behind it is started before the task, with the rest of
			// the entitlement.
			*m = specs.Mount{
				Destination: localoci.NANSocketContainerDir,
				Type:        "bind",
				Source:      nanAppSocketDir(cfg.AppID),
				Options:     []string{"rbind", "nosuid", "noexec", "nodev", "ro"},
			}
			changed = true
			continue
		}
		if m.Source != m.Destination {
			continue
		}
		switch m.Destination {
		case "/sys":
			changed = replaceMountOption(m, "rbind", "bind") || changed
		case "/dev", "/dev/dri", "/dev/snd", "/dev/bus/usb", "/dev/input": // Each device directory is a separate mount.
			if replaceMountOption(m, "rw", "ro") {
				changed = true
			} else if !slices.Contains(m.Options, "ro") {
				m.Options = append(m.Options, "ro")
				changed = true
			}
		}
	}

	if spec.Linux == nil || spec.Linux.Seccomp == nil {
		return changed
	}
	// The build entitlement lifts the namespace rules, unshare among them, and
	// keeps clone3 with them.
	denied := func(syscall string) bool {
		return slices.ContainsFunc(spec.Linux.Seccomp.Syscalls, func(rule specs.LinuxSyscall) bool {
			return rule.Action == specs.ActErrno && slices.Contains(rule.Names, syscall)
		})
	}
	if denied("unshare") && !denied("clone3") {
		enosys := uint(38) // ENOSYS: libc falls back to clone, which the filter can inspect
		spec.Linux.Seccomp.Syscalls = append(spec.Linux.Seccomp.Syscalls, specs.LinuxSyscall{
			Names: []string{"clone3"}, Action: specs.ActErrno, ErrnoRet: &enosys,
		})
		changed = true
	}
	return changed
}

func replaceMountOption(m *specs.Mount, from, to string) bool {
	i := slices.Index(m.Options, from)
	if i < 0 {
		return false
	}
	m.Options[i] = to
	return true
}

// Resource tuning is optional. A task must never start with stale device
// bindings or permissions that the current policy has revoked.
func (c *Client) persistStartPolicy(ctx context.Context, ctr containerdclient.Container, spec *specs.Spec, cfg *appconfig.AppConfig, serialChanged, resourceChanged bool) error {
	isolationChanged := refreshIsolationPolicy(spec, cfg)
	if !serialChanged && !isolationChanged && !resourceChanged {
		return nil
	}
	if err := ctr.Update(ctx, withUpdatedContainerSpec(spec)); err != nil {
		if isolationChanged {
			return fmt.Errorf("persisting required isolation policy: %w", err)
		}
		if serialChanged {
			return fmt.Errorf("persisting refreshed serial devices: %w", err)
		}
		c.logger.Warn("could not save the app resource policy", zap.String("app_id", cfg.AppID), zap.Error(err))
	}
	return nil
}
