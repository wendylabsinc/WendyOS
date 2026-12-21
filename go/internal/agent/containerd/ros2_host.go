package containerd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/ros2inspection"
)

const (
	ros2HostSidecarName = "wendy-ros2-host-inspector"
	// A separate label keeps host inspection out of app discovery, default
	// Exec selection, anchor verification, and app-sidecar reconciliation.
	labelKeyROS2HostSidecar      = "sh.wendy/ros2.host-inspector"
	ros2HostProfilePath          = "/var/wendy/ros2-host-inspection/fastdds.xml"
	ros2HostProfileMount         = "/etc/wendy-fastdds.xml"
	ros2HostImage                = "ghcr.io/wendylabsinc/wendy-ros2-inspector@" + ros2InspectorVersion
	labelKeyROS2InspectorVersion = "sh.wendy/ros2.inspector.version"
	ros2InspectorVersion         = "sha256:eed8ef1cd1cad7e70b0481859e72fa8d21f5c0da420b77d0c21e642e54ab557c"
	ros2InspectorSetup           = "/opt/wendy-ros2/install/setup.sh"
)

// Explicit UDP transports avoid FastRTPS assuming it can share sample buffers
// with host processes. The inspector keeps its own IPC namespace and /dev/shm.
const ros2HostFastDDSProfile = `<profiles xmlns="http://www.eprosima.com/XMLSchemas/fastRTPS_Profiles">
<transport_descriptors><transport_descriptor><transport_id>wendy_udp</transport_id><type>UDPv4</type></transport_descriptor></transport_descriptors>
<participant profile_name="wendy_host_inspection" is_default_profile="true"><rtps><userTransports><transport_id>wendy_udp</transport_id></userTransports><useBuiltinTransports>false</useBuiltinTransports></rtps></participant>
</profiles>`

// EnsureHostROS2Sidecar provisions one fixed, unprivileged inspector independently
// of running app containers. Only an explicit host-scoped inspection calls it.
// The image is cached after first use; no package installation or app deployment
// is performed. A domain is selected per Exec, never by changing an app config.
func (c *Client) EnsureHostROS2Sidecar(ctx context.Context, opts ros2inspection.HostOptions) (services.ROS2Sidecar, error) {
	if err := opts.Validate(); err != nil {
		return services.ROS2Sidecar{}, err
	}
	return c.ensureStandaloneROS2Sidecar(ctx, ros2HostSidecarName, labelKeyROS2HostSidecar, opts.DomainID, ros2HostSidecarSpec(ros2HostProfilePath))
}

// ensureStandaloneROS2Sidecar shares image preparation and lifecycle management
// between the restricted host inspector and the full system CLI. Their distinct
// labels keep command permissions and app-sidecar reconciliation separate.
func (c *Client) ensureStandaloneROS2Sidecar(ctx context.Context, name, label string, domain int, spec *localoci.Spec) (services.ROS2Sidecar, error) {
	ctx = c.withNamespace(ctx)
	sidecar := services.ROS2Sidecar{Name: name, Distro: ros2inspection.HostDistro, RMW: ros2inspection.FastRTPSRMW, DomainID: domain}
	c.mu.Lock()
	_, running, err := c.lookupStandaloneROS2SidecarLocked(ctx, name, label)
	c.mu.Unlock()
	if err != nil {
		return services.ROS2Sidecar{}, err
	}
	if running {
		return sidecar, nil
	}

	// Keep downloads outside the container lock and let failed or canceled
	// callers return before competing for the lock again.
	image, err := c.ros2ImagePreparation.wait(ctx, c.prepareROS2InspectorImage)
	if err != nil {
		return services.ROS2Sidecar{}, err
	}

	// Another request could have created the inspector during preparation.
	// Check it again under the same lock used to create or replace it.
	c.mu.Lock()
	defer c.mu.Unlock()
	outdated, running, err := c.lookupStandaloneROS2SidecarLocked(ctx, name, label)
	if err != nil {
		return services.ROS2Sidecar{}, err
	}
	if running {
		return sidecar, nil
	}
	if err := os.MkdirAll(filepath.Dir(ros2HostProfilePath), 0o750); err != nil {
		return services.ROS2Sidecar{}, err
	}
	// The file contains only a fixed transport configuration, no sensor data.
	if err := os.WriteFile(ros2HostProfilePath, []byte(ros2HostFastDDSProfile), 0o444); err != nil {
		return services.ROS2Sidecar{}, err
	}
	placeROS2Helper(spec, name, c.ros2HelperUnified())
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return services.ROS2Sidecar{}, err
	}
	// Keep the previous inspector intact if fetching the new image fails.
	if outdated != nil {
		if err := c.deleteROS2Sidecar(ctx, outdated); err != nil {
			return services.ROS2Sidecar{}, err
		}
	}
	ctr, err := c.client.NewContainer(ctx, name,
		containerd.WithImage(image), containerd.WithNewSnapshot(name, image),
		containerd.WithContainerLabels(map[string]string{label: ros2inspection.HostDistro, labelKeyROS2RMW: ros2inspection.FastRTPSRMW, labelKeyROS2InspectorVersion: ros2InspectorVersion}),
		containerd.WithNewSpec(oci.WithSpecFromBytes(specJSON)),
	)
	if err != nil {
		return services.ROS2Sidecar{}, fmt.Errorf("creating host ROS 2 inspector: %w", err)
	}
	task, err := ctr.NewTask(ctx, cio.NullIO)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = ctr.Delete(cleanupCtx, containerd.WithSnapshotCleanup)
		return services.ROS2Sidecar{}, fmt.Errorf("creating host inspector task: %w", err)
	}
	if err := task.Start(ctx); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = task.Delete(cleanupCtx, containerd.WithProcessKill)
		_ = ctr.Delete(cleanupCtx, containerd.WithSnapshotCleanup)
		return services.ROS2Sidecar{}, fmt.Errorf("starting host inspector: %w", err)
	}
	return sidecar, nil
}

// lookupStandaloneROS2SidecarLocked identifies a running inspector to reuse
// or an existing inspector that can be replaced. The caller must hold c.mu.
func (c *Client) lookupStandaloneROS2SidecarLocked(ctx context.Context, name, label string) (outdated containerd.Container, running bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	existing, err := c.client.LoadContainer(ctx, name)
	if errdefs.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("loading host inspector: %w", err)
	}
	labels, err := existing.Labels(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("reading host inspector labels: %w", err)
	}
	if labels[label] != ros2inspection.HostDistro {
		return nil, false, fmt.Errorf("container name %q is already in use by a different workload", name)
	}
	if task, err := existing.Task(ctx, nil); err == nil && labels[labelKeyROS2InspectorVersion] == ros2InspectorVersion && nonRootROS2Helper(ctx, existing) {
		if status, err := task.Status(ctx); err == nil && status.Status == containerd.Running {
			return nil, true, nil
		}
	}
	if c.sidecarHasActiveExecsLocked(name) {
		return nil, false, fmt.Errorf("host inspector is restarting with an inspection in flight; retry")
	}
	return existing, false, nil
}

func ros2HostSidecarSpec(profilePath string) *localoci.Spec {
	spec := localoci.DefaultSpec("rootfs", []string{"sleep", "infinity"})
	spec.Process.User = localoci.User{UID: 65534, GID: 65534}
	spec.Process.Capabilities = &localoci.LinuxCapabilities{}
	spec.Root.Readonly = true
	var namespaces []localoci.LinuxNamespace
	for _, ns := range spec.Linux.Namespaces {
		if ns.Type != "network" {
			namespaces = append(namespaces, ns)
		}
	}
	spec.Linux.Namespaces = namespaces
	spec.Process.Env = append(spec.Process.Env,
		"HOME=/tmp", "ROS_LOG_DIR=/tmp/ros-logs", "RMW_IMPLEMENTATION="+ros2inspection.FastRTPSRMW,
		"ROS_LOCALHOST_ONLY=0", "ROS_AUTOMATIC_DISCOVERY_RANGE=SUBNET",
		"FASTRTPS_DEFAULT_PROFILES_FILE="+ros2HostProfileMount,
		"FASTDDS_DEFAULT_PROFILES_FILE="+ros2HostProfileMount,
	)
	spec.Mounts = append(spec.Mounts,
		localoci.Mount{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777", "size=64m"}},
		localoci.Mount{Destination: ros2HostProfileMount, Type: "bind", Source: profilePath, Options: []string{"bind", "ro", "nosuid", "nodev", "noexec"}},
	)
	return spec
}

// Defense in depth: even a future caller of ExecROS2 cannot use the standalone
// host inspector to publish, call services/actions, or run arbitrary ros2 verbs.
func hostROS2InspectionArgs(args []string) ([]string, error) {
	if len(args) < 2 || args[0] != "topic" {
		return nil, fmt.Errorf("host inspector permits only topic list, info, echo and hz")
	}
	valid := false
	switch args[1] {
	case "list":
		valid = len(args) == 2 || (len(args) == 3 && args[2] == "-t")
	case "info":
		valid = (len(args) == 3 && strings.HasPrefix(args[2], "/")) || (len(args) == 4 && args[2] == "-v" && strings.HasPrefix(args[3], "/"))
	case "echo", "hz":
		valid = len(args) == 3 && strings.HasPrefix(args[2], "/")
	}
	if !valid {
		return nil, fmt.Errorf("unsupported command for read-only host ROS 2 inspection")
	}
	out := append([]string(nil), args...)
	if args[1] == "list" || args[1] == "info" {
		// Humble NodeStrategy accepts these flags. Direct discovery avoids a
		// persistent host DDS daemon or cached results from an earlier request.
		out = append(out, "--no-daemon", "--spin-time", "2")
	}
	return out, nil
}

func ros2ExecDiscoveryEnv(host bool) []string {
	if host {
		return []string{"ROS_LOCALHOST_ONLY=0", "ROS_AUTOMATIC_DISCOVERY_RANGE=SUBNET"}
	}
	return []string{"ROS_LOCALHOST_ONLY=1", "ROS_AUTOMATIC_DISCOVERY_RANGE=LOCALHOST"}
}
