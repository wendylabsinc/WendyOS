package containerd

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/google/uuid"
	"github.com/moby/sys/user"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const (
	rootImageLabel = "sh.wendy/container-root.digest"
	subIDCount     = 65536
)

// Authorize after resolution, including passwd aliases and numeric spellings.
// A request in the image alone has no authority. The deployment needs both an
// explicit owner grant and separate, host-provisioned subordinate IDs.
func (c *Client) authorizeImageUser(ctx context.Context, spec *localoci.Spec, cfg *appconfig.AppConfig, u localoci.User, requested string) error {
	remap := cfg.HasEntitlement(appconfig.EntitlementContainerRoot)
	if u.UID != 0 {
		if remap {
			return fmt.Errorf("container-root requires an explicit UID 0 in the image; remove the entitlement to run as UID %d", u.UID)
		}
		if cfg.HasEntitlement(appconfig.EntitlementBuild) {
			return fmt.Errorf("the privileged build entitlement requires an owner-approved, remapped container-root deployment")
		}
		return nil
	}
	if !remap {
		return fmt.Errorf("image USER %q resolves to UID 0; choose a non-root USER or omit USER to run as 65532:65532", requested)
	}
	if role, closed := trustedkeys.CallerRole(ctx); !closed || role != trustedkeys.RoleOwner {
		return fmt.Errorf("container-root requires the device owner key on a Closed device")
	}
	if appconfig.IsSharedNamespaceIsolation(cfg.Isolation) {
		return fmt.Errorf("container-root requires isolated namespaces")
	}
	for _, ent := range cfg.Entitlements {
		switch ent.Type {
		case appconfig.EntitlementContainerRoot, appconfig.EntitlementHTTP, appconfig.EntitlementMCP, appconfig.EntitlementPersist, appconfig.EntitlementBuild:
		case appconfig.EntitlementNetwork:
			if ent.Mode != "none" && ent.Mode != "bridge" && ent.Mode != "mesh" {
				return fmt.Errorf("container-root requires private networking")
			}
		default:
			return fmt.Errorf("the %s entitlement requires host access and cannot be combined with container-root", ent.Type)
		}
	}
	if u.GID >= subIDCount || slices.ContainsFunc(u.AdditionalGids, func(id uint32) bool { return id >= subIDCount }) {
		return fmt.Errorf("image USER %q has a group outside the container-root mapping", requested)
	}
	uid, gid, err := c.rootMappings(cfg.AppID, cfg.ServiceName)
	if err != nil {
		return err
	}
	spec.Linux.Namespaces = append(spec.Linux.Namespaces, localoci.LinuxNamespace{Type: "user"})
	spec.Linux.UIDMappings, spec.Linux.GIDMappings = uid, gid
	return nil
}

// SnapshotKey encodes the app and service unambiguously, even for app IDs
// with underscores. Subordinate ranges are allocated by the device owner.
func (c *Client) rootMappings(appID, service string) ([]specs.LinuxIDMapping, []specs.LinuxIDMapping, error) {
	dir := c.subIDDir
	if dir == "" {
		dir = "/etc"
	}
	key := SnapshotKey(appID, service)
	uid, err := subordinateRange(filepath.Join(dir, "subuid"), key)
	if err != nil {
		return nil, nil, err
	}
	gid, err := subordinateRange(filepath.Join(dir, "subgid"), key)
	if err != nil {
		return nil, nil, err
	}
	return uid, gid, nil
}

func subordinateRange(path, name string) ([]specs.LinuxIDMapping, error) {
	entries, err := user.ParseSubIDFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading container-root ranges for %s: %w", name, err)
	}
	i := slices.IndexFunc(entries, func(e user.SubID) bool { return e.Name == name })
	if i < 0 || entries[i].Count < subIDCount || entries[i].SubID < subIDCount || entries[i].SubID > math.MaxUint32-subIDCount {
		return nil, fmt.Errorf("container-root requires a dedicated range of %d high IDs for %s in %s", subIDCount, name, path)
	}
	start := entries[i].SubID
	for j, other := range entries {
		if j == i {
			continue
		}
		if other.Name == name || (other.SubID < start+subIDCount && other.Count > start-other.SubID) {
			return nil, fmt.Errorf("ambiguous or overlapping container-root range for %s in %s", name, path)
		}
	}
	return []specs.LinuxIDMapping{{HostID: uint32(start), Size: subIDCount}}, nil
}

// The cached image preparation has no per-app ID mappings. A mapped app must
// always request its own remapped snapshot, including on orphan recovery.
func appSnapshot(key string, image containerd.Image, uid, gid []specs.LinuxIDMapping) containerd.NewContainerOpts {
	if len(uid) == 0 && len(gid) == 0 {
		return containerd.WithNewSnapshot(key, image)
	}
	return containerd.WithNewSnapshot(key, image, containerd.WithUserNSRemapperLabels(uid, gid))
}

// Reserve the mapped rootfs before removing a working container. In
// particular, an incompatible snapshotter must fail before the swap, never
// fall back to a normal snapshot. A lease protects it until NewContainer.
func (c *Client) prepareMappedRootfs(ctx context.Context, image containerd.Image, uid, gid []specs.LinuxIDMapping) (*preparedSnapshot, error) {
	ctx, release, err := c.client.WithLease(ctx, leases.WithExpiration(unpackLeaseExpiration))
	if err != nil {
		return nil, fmt.Errorf("leasing container-root snapshot: %w", err)
	}
	cleanupCtx := c.withNamespace(context.Background())
	key := "wendy-mapped-" + uuid.NewString()
	opt := appSnapshot(key, image, uid, gid)
	if err := opt(ctx, c.client, &containers.Container{Snapshotter: c.snapshotter}); err != nil {
		_ = release(cleanupCtx)
		return nil, fmt.Errorf("preparing container-root snapshot: %w", err)
	}
	return &preparedSnapshot{
		key:     key,
		release: func() { _ = release(cleanupCtx) },
		remove:  func() { _ = c.client.SnapshotService(c.snapshotter).Remove(cleanupCtx, key) },
	}, nil
}

// Recheck the device allocation before starting a saved root container. A
// changed or removed reservation must not start a task under reassigned IDs.
func (c *Client) validateStoredIdentity(spec *specs.Spec, labels map[string]string) error {
	if spec == nil || spec.Process == nil || spec.Linux == nil {
		return fmt.Errorf("missing saved app identity; redeploy the app")
	}
	mapped := entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementContainerRoot)
	if !mapped {
		if spec.Process.User.UID == 0 {
			return fmt.Errorf("the saved app uses unmapped UID 0; redeploy it with a non-root image user")
		}
		return nil
	}
	if labels[rootImageLabel] == "" || spec.Process.User.UID != 0 || !slices.Contains(spec.Linux.Namespaces, specs.LinuxNamespace{Type: specs.UserNamespace}) {
		return fmt.Errorf("missing container-root identity or private user namespace; redeploy the app")
	}
	uid, gid, err := c.rootMappings(labels[labelKeyAppID], labels[labelKeyServiceName])
	if err != nil {
		return err
	}
	if !slices.Equal(spec.Linux.UIDMappings, uid) || !slices.Equal(spec.Linux.GIDMappings, gid) {
		return fmt.Errorf("container-root ID mappings changed; redeploy the app with the owner key")
	}
	return nil
}
