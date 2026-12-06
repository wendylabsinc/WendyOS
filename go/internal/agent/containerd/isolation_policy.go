package containerd

import (
	"slices"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// refreshIsolationPolicy brings a saved spec's host binds and seccomp filter in
// line with what the oci package gives a new container. A container outlives
// the agent that made it, so without this an app keeps its earlier isolation
// until someone redeploys it. It changes the next task only.
func refreshIsolationPolicy(spec *specs.Spec, appID string) bool {
	changed := false
	for i := range spec.Mounts {
		m := &spec.Mounts[i]
		switch {
		case m.Type != "bind":
		case m.Source == localoci.NANControlSocketHostPath:
			// nan: the agent's filtered socket in place of wpa_supplicant's own.
			// The relay behind it is started before the task, with the rest of
			// the entitlement.
			*m = specs.Mount{
				Destination: localoci.NANSocketContainerDir,
				Type:        "bind",
				Source:      nanAppSocketDir(appID),
				Options:     []string{"rbind", "nosuid", "noexec", "nodev", "ro"},
			}
			changed = true
		case m.Source != m.Destination:
		case m.Destination == "/sys": // host networking: leave the host's debugfs, tracefs and configfs behind
			changed = replaceMountOption(m, "rbind", "bind") || changed
		case m.Destination == "/dev": // camera: the host's device tree, opened but not rewritten
			changed = replaceMountOption(m, "rw", "ro") || changed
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
