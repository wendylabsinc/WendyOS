package containerd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/devcover"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// The -secure FastRPC nodes in an npu container that sees the host's /dev.
//
// The npu entitlement grants the FastRPC nodes one by one and never a -secure
// one. A container with its own /dev holds only the granted nodes. One whose
// /dev is the host's (the camera entitlement binds it) has every -secure node
// there by name as well, and the device cgroup refuses them with EPERM.
// Qualcomm's FastRPC library opens the -secure name first and goes on to the
// granted node only when that name is missing (ENOENT) or the file mode
// refuses it (EACCES), so for a root process the EPERM ends the attempt and
// the app has no NPU (WDY-4494).
//
// A path under a bound /dev cannot be removed, only covered. So each -secure
// name the container can see is covered with the granted node beside it, in
// the new task's mount namespace, between NewTask and Start like the camera
// shares. The kernel tells the two nodes apart by device, not by name, so the
// library gets what its own fallback would have opened. A cover grants
// nothing: the name leads to a node the app already holds, and the device
// cgroup still decides every open.

// fastRPCCoverBudget bounds the covers of one start.
const fastRPCCoverBudget = time.Second

// fastRPCCover is one -secure name and the node that stands in for it.
type fastRPCCover struct {
	node   string // host path of a FastRPC node the spec grants
	secure string // the -secure name beside it, as the container sees it
}

// secureFastRPCCovers lists a cover for each FastRPC node the spec grants. A
// -secure name the spec mounts itself is left alone.
func secureFastRPCCovers(spec *oci.Spec) []fastRPCCover {
	if spec == nil {
		return nil
	}
	mounted := make(map[string]bool, len(spec.Mounts))
	for _, m := range spec.Mounts {
		mounted[m.Destination] = true
	}
	var covers []fastRPCCover
	for _, m := range spec.Mounts {
		if !localoci.IsFastrpcNode(m.Destination) || !localoci.IsGrantableFastrpcNode(m.Destination) {
			continue
		}
		if secure := localoci.FastrpcSecureNode(m.Destination); !mounted[secure] {
			covers = append(covers, fastRPCCover{node: m.Source, secure: secure})
		}
	}
	return covers
}

// coverSecureFastRPCNames applies, inside the mount namespace of the task pid,
// each cover whose -secure name is a device node there. It returns the names
// it covered and an error for each one it could not. A name that is missing
// needs no cover: that is every container with its own /dev.
func coverSecureFastRPCNames(pid uint32, covers []fastRPCCover) (covered []string, errs []error) {
	root := "/proc/" + strconv.FormatUint(uint64(pid), 10) + "/root"
	var visible []fastRPCCover
	for _, cover := range covers {
		// Lstat: only a device node at the name itself is covered.
		fi, err := os.Lstat(root + cover.secure)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", cover.secure, err))
		case fi.Mode()&os.ModeCharDevice != 0:
			visible = append(visible, cover)
		}
	}
	if len(visible) == 0 {
		return nil, errs
	}

	ns, err := taskMountNamespace(pid)
	if err != nil {
		return nil, append(errs, fmt.Errorf("opening the task's mount namespace: %w", err))
	}
	defer ns.Close()
	deadline := time.Now().Add(fastRPCCoverBudget)
	for _, cover := range visible {
		if err := devcover.Cover(ns, cover.node, cover.secure, time.Until(deadline)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cover.secure, err))
			continue
		}
		covered = append(covered, cover.secure)
	}
	return covered, errs
}

// taskMountNamespace pins pid's mount namespace for covering. The host's own
// (the agent's or init's) is refused, as for the camera shares: a cover there
// would put the granted node over the host's -secure name, for every process
// on the device. So is any pid when the host's namespaces cannot be read to
// rule that out.
func taskMountNamespace(pid uint32) (*devcover.Namespace, error) {
	ns, err := devcover.Open(pid)
	if err != nil {
		return nil, err
	}
	inode, err := ns.Inode()
	if err == nil {
		host, hostErr := hostMountNamespaceInodes()
		switch {
		case hostErr != nil:
			err = fmt.Errorf("the host's mount namespace could not be read to tell it from pid %d's: %w", pid, hostErr)
		case slices.Contains(host, inode):
			err = fmt.Errorf("pid %d is in the host's mount namespace (the agent's or init's)", pid)
		}
	}
	if err != nil {
		ns.Close()
		return nil, err
	}
	return ns, nil
}

func hostMountNamespaceInodes() ([]uint64, error) {
	var inodes []uint64
	for _, path := range []string{"/proc/self/ns/mnt", "/proc/1/ns/mnt"} {
		fi, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("%s has no inode", path)
		}
		inodes = append(inodes, uint64(st.Ino))
	}
	return inodes, nil
}

// coverSecureFastRPCNames covers the -secure FastRPC names an npu app's new
// task can see, while the runtime still holds its entrypoint. Each failure is
// logged and dropped: the start goes ahead, and an app whose image works
// around the refusal runs as before.
func (c *Client) coverSecureFastRPCNames(ctx context.Context, container containerd.Container, appName string, pid uint32) {
	spec, err := container.Spec(ctx)
	if err != nil {
		c.logger.Warn("could not read the spec to cover the -secure FastRPC nodes; if the app sees the host's /dev it may not reach the NPU",
			zap.String("app_name", appName), zap.Error(err))
		return
	}
	covered, errs := coverSecureFastRPCNames(pid, secureFastRPCCovers(spec))
	for _, err := range errs {
		c.logger.Warn("-secure FastRPC node not covered; the app may not reach the NPU",
			zap.String("app_name", appName), zap.Error(err))
	}
	if len(covered) > 0 {
		c.logger.Info("Covered the -secure FastRPC nodes the app can see with its granted ones",
			zap.String("app_name", appName), zap.Strings("nodes", covered))
	}
}
