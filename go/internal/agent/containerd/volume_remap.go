package containerd

import (
	"context"
	"errors"
	"fmt"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-spec/specs-go/features"
	"go.uber.org/zap"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// remapRootVolumes gives a non-root app access to volumes that hold root's
// files. An app that fails to start is worse than one that cannot write, so a
// host without ID-mapped mounts gets an ordinary mount.
func (c *Client) remapRootVolumes(ctx context.Context, appName string, spec *localoci.Spec) {
	err := localoci.RemapRootVolumes(spec, func(dir string, uids, gids []specs.LinuxIDMapping) error {
		if err := c.runtimeRemapsMounts(ctx); err != nil {
			return err
		}
		return checkRemappedMount(dir, uids, gids)
	})
	if err != nil {
		c.logger.Warn("a volume holds root's files and could not be remapped; the app may be denied access",
			zap.String("app_name", appName), zap.Error(err))
	}
}

// runtimeRemapsMounts reports why the container runtime cannot remap mounts.
// Older runtimes ignore the mapping or refuse to start the container.
func (c *Client) runtimeRemapsMounts(ctx context.Context) error {
	info, err := c.client.RuntimeInfo(ctx, "", nil)
	if err != nil {
		return fmt.Errorf("reading the container runtime's features: %w", err)
	}
	f, ok := info.Features.(*features.Features)
	if !ok || f.Linux == nil || f.Linux.MountExtensions == nil || f.Linux.MountExtensions.IDMap == nil ||
		f.Linux.MountExtensions.IDMap.Enabled == nil || !*f.Linux.MountExtensions.IDMap.Enabled {
		return errors.New("the container runtime does not support ID-mapped mounts")
	}
	return nil
}
