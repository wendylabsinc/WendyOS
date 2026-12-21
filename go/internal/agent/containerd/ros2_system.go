package containerd

import (
	"context"
	"fmt"
	"os"
	"syscall"

	containerd "github.com/containerd/containerd/v2/client"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
)

const (
	ros2SystemSidecarName = "wendy-ros2-system-cli"
	// System CLI containers have no app anchor. A separate label keeps the app
	// reaper from removing them and preserves the restricted host inspector.
	labelKeyROS2SystemSidecar = "sh.wendy/ros2.system-cli"
)

// EnsureSystemROS2Sidecar provides the full CLI for the device's DDS graph when
// no ROS 2 app is running. Robots such as Unitree can expose DDS without a ros2
// executable on the host, so use a cached ROS image rather than host binaries.
func (c *Client) EnsureSystemROS2Sidecar(ctx context.Context) (services.ROS2Sidecar, error) {
	if err := prepareROS2BagDir(ROS2BagDir); err != nil {
		return services.ROS2Sidecar{}, fmt.Errorf("creating ROS 2 bag directory: %w", err)
	}
	return c.ensureStandaloneROS2Sidecar(ctx, ros2SystemSidecarName, labelKeyROS2SystemSidecar, 0, ros2SystemSidecarSpec(ros2HostProfilePath))
}

func ros2SystemSidecarSpec(profilePath string) *localoci.Spec {
	spec := ros2HostSidecarSpec(profilePath)
	grantROS2BagAccess(spec)
	return spec
}

// The helper may reuse the app image. A sidecar created before the switch to
// non-root must be recreated even if its image and anchor are still current.
func nonRootROS2Helper(ctx context.Context, ctr containerd.Container) bool {
	spec, err := ctr.Spec(ctx)
	return err == nil && spec != nil && spec.Process != nil && spec.Process.User.UID != 0
}

// This agent-managed directory is separate from application volumes. Preserve
// the owner and contents of all existing recordings and grant only the helper
// group access to create new ones.
func prepareROS2BagDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Chown(-1, int(ros2BagGID)); err != nil {
		return err
	}
	return dir.Chmod(ROS2BagDirMode)
}

func grantROS2BagAccess(spec *localoci.Spec) {
	spec.Process.User.AdditionalGids = append(spec.Process.User.AdditionalGids, ros2BagGID)
	spec.Mounts = append(spec.Mounts, localoci.Mount{
		Destination: ROS2BagDir, Type: "bind", Source: ROS2BagDir,
		Options: []string{"bind", "rw", "nosuid", "nodev", "noexec"},
	})
}
