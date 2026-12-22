package containerd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/lteverify"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// ImportRelease writes a verified registry release (registry plan T14) into
// the content store and names it ReleaseImageName, labelled with its app and
// release identity. containerd checks every blob against its digest again as
// it commits it.
func (c *Client) ImportRelease(ctx context.Context, img services.ReleaseImage) error {
	if err := appconfig.ValidateAppID(img.AppID); err != nil {
		return fmt.Errorf("invalid app ID: %w", err)
	}
	if !isCanonicalUUID(img.ReleaseID) {
		return errors.New("invalid release id: want a canonical lowercase UUID")
	}
	manifestDigest, err := digest.Parse(img.ManifestDigest)
	if err != nil || digest.FromBytes(img.Manifest) != manifestDigest {
		return fmt.Errorf("manifest does not match %q", img.ManifestDigest)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(img.Manifest, &manifest); err != nil {
		return fmt.Errorf("parsing manifest: %w", err)
	}

	ctx = c.withNamespace(ctx)
	cleanupCtx := c.withNamespace(context.Background())
	return withImportLease(ctx, cleanupCtx, c.client.LeasesService(), c.logger, func(ctx context.Context) error {
		return c.importRelease(ctx, img, manifest, manifestDigest)
	})
}

// withImportLease runs fn under a lease that roots what it writes, then
// deletes the lease with a synchronous garbage collection: whatever no image
// record took over (a cancelled or failed import) is collected before it
// returns, so no decrypted layer stays in the content store. A kill leaves
// the lease to its expiration (assembleLeaseExpiration).
func withImportLease(ctx, cleanupCtx context.Context, lm leaseGCer, logger *zap.Logger, fn func(context.Context) error) error {
	l, err := lm.Create(ctx, leases.WithRandomID(), leases.WithExpiration(assembleLeaseExpiration))
	if err != nil {
		return fmt.Errorf("creating import lease: %w", err)
	}
	defer func() {
		if err := lm.Delete(cleanupCtx, l, leases.SynchronousDelete); err != nil {
			logger.Warn("Failed to release import lease; relying on expiration backstop", zap.Error(err))
		}
	}()
	return fn(leases.WithLease(ctx, l.ID))
}

func (c *Client) importRelease(ctx context.Context, img services.ReleaseImage, manifest ocispec.Manifest, manifestDigest digest.Digest) error {
	cs := c.client.ContentStore()
	children := append([]ocispec.Descriptor{manifest.Config}, manifest.Layers...)
	manifestLabels := map[string]string{"containerd.io/gc.ref.content.config": manifest.Config.Digest.String()}
	for i, d := range children {
		if i > 0 {
			manifestLabels["containerd.io/gc.ref.content.l."+strconv.Itoa(i-1)] = d.Digest.String()
		}
		path, ok := img.Blobs[d.Digest.String()]
		if !ok {
			return fmt.Errorf("blob %s missing from the release", d.Digest)
		}
		if err := writeBlobFile(ctx, cs, path, d); err != nil {
			return err
		}
	}
	mediaType := manifest.MediaType
	if mediaType == "" {
		mediaType = ocispec.MediaTypeImageManifest
	}
	manifestDesc := ocispec.Descriptor{MediaType: mediaType, Digest: manifestDigest, Size: int64(len(img.Manifest))}
	if err := content.WriteBlob(ctx, cs, manifestDigest.String(), bytes.NewReader(img.Manifest), manifestDesc, content.WithLabels(manifestLabels)); err != nil {
		if !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("writing manifest blob: %w", err)
		}
		fieldpaths := make([]string, 0, len(manifestLabels))
		for k := range manifestLabels {
			fieldpaths = append(fieldpaths, "labels."+k)
		}
		if _, err := cs.Update(ctx, content.Info{Digest: manifestDigest, Labels: manifestLabels}, fieldpaths...); err != nil {
			return fmt.Errorf("labelling existing manifest blob: %w", err)
		}
	}

	// The release is online now. Verify its proof and durably cache Wendy's
	// trust bundle before making the image available to an offline launch.
	if img.AppID == lteverify.AppID && manifest.Annotations[lteverify.BundleAnnotation] != "" {
		if c.lteAppVerifier == nil {
			return errors.New("no LTE app verifier is configured")
		}
		if err := c.lteAppVerifier.PrepareLTEApp(ctx, img.ManifestDigest); err != nil {
			return fmt.Errorf("preparing signed LTE release: %w", err)
		}
	}
	labels := map[string]string{labelKeyAppID: img.AppID}
	addReleaseIdentity(labels, img.ManifestDigest, &img.ReleaseID)
	record := images.Image{Name: services.ReleaseImageName(img.AppID, img.ReleaseID), Target: manifestDesc, Labels: labels}
	is := c.client.ImageService()
	if _, err := is.Create(ctx, record); err != nil {
		if !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("creating image %q: %w", record.Name, err)
		}
		if _, err := is.Update(ctx, record, "target", "labels"); err != nil {
			return fmt.Errorf("updating image %q: %w", record.Name, err)
		}
	}
	c.logger.Info("Imported registry release",
		zap.String("name", record.Name), zap.String("app_id", img.AppID),
		zap.String("release_id", img.ReleaseID), zap.String("manifest_digest", img.ManifestDigest))
	return nil
}

func writeBlobFile(ctx context.Context, cs content.Store, path string, desc ocispec.Descriptor) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	err = content.WriteBlob(ctx, cs, desc.Digest.String(), f, desc)
	if err != nil && !errdefs.IsAlreadyExists(err) {
		return fmt.Errorf("writing blob %s: %w", desc.Digest, err)
	}
	return nil
}

// The postbox finds these through an interface check; this keeps them in
// step with it.
var _ interface {
	ReleaseApps(ctx context.Context, app string, keep []string) ([]string, error)
	ReleasesInUse(ctx context.Context, app string) ([]string, error)
	DeleteReleaseImages(ctx context.Context, app string, keep []string) error
	HasRelease(ctx context.Context, app, release, manifestDigest string) bool
	ReleaseLabels(ctx context.Context, app, release, manifestDigest string) (map[string]string, error)
	AppState(ctx context.Context, app string) (services.AppContainerState, error)
} = (*Client)(nil)

// removableRelease reports whether image name is a release of app (any app's
// when app is "") whose release id is not in keep.
func removableRelease(name, app string, keep []string) bool {
	rest, ok := strings.CutPrefix(name, services.ReleaseImagePrefix)
	if !ok {
		return false
	}
	owner, release, ok := strings.Cut(rest, ":")
	return ok && (app == "" || owner == app) && !slices.Contains(keep, release)
}

// ReleaseApps lists the apps that have a container running a removable
// release (removableRelease); the caller deletes them through the agent's
// app delete path before DeleteReleaseImages.
func (c *Client) ReleaseApps(ctx context.Context, app string, keep []string) ([]string, error) {
	ctrs, err := c.client.ContainerService().List(c.withNamespace(ctx), fmt.Sprintf("labels.%q", labelKeyAppID))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	return releaseApps(ctrs, app, keep), nil
}

// HasRelease reports whether the release image is in containerd with the
// signed manifest digest.
func (c *Client) HasRelease(ctx context.Context, app, release, manifestDigest string) bool {
	_, err := c.releaseImage(c.withNamespace(ctx), services.ReleaseImageName(app, release), manifestDigest)
	return err == nil
}

// releaseImage is the image under a release name only when its manifest is
// the signed digest: anything else under that name is not the release.
func (c *Client) releaseImage(ctx context.Context, name, signed string) (containerd.Image, error) {
	img, err := c.client.GetImage(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("release image %q is not on the device: %w", name, err)
	}
	if err := checkReleaseDigest(img.Target().Digest.String(), signed); err != nil {
		return nil, err
	}
	return img, nil
}

// splitReleaseRef splits a release reference into its image name and the
// signed manifest digest it must have.
func splitReleaseRef(ref string) (name, digest string, err error) {
	name, digest, ok := strings.Cut(ref, "@")
	if !ok || digest == "" {
		return "", "", fmt.Errorf("release image %q is not pinned to a signed manifest digest", ref)
	}
	return name, digest, nil
}

// checkReleaseDigest refuses an image whose manifest is not the signed one.
func checkReleaseDigest(got, signed string) error {
	if got != signed {
		return fmt.Errorf("release image is %s, not the signed %q", got, signed)
	}
	return nil
}

// ReleaseLabels are the labels of the verified release image's config, where
// publish puts the app definition (services.AppConfigLabel). The image is
// bound to the signed digest by releaseImage; its config blob was checked
// against its digest when ImportRelease wrote it (reads are not re-verified,
// so tampering with the content store needs root on the device). Only
// ImportRelease writes names under the release prefix: AssembleImage refuses
// them and createContainer never pulls them.
func (c *Client) ReleaseLabels(ctx context.Context, app, release, manifestDigest string) (map[string]string, error) {
	ctx = c.withNamespace(ctx)
	img, err := c.releaseImage(ctx, services.ReleaseImageName(app, release), manifestDigest)
	if err != nil {
		return nil, err
	}
	spec, err := img.Spec(ctx)
	if err != nil {
		return nil, fmt.Errorf("release image config: %w", err)
	}
	return spec.Config.Labels, nil
}

// AppState is app's container (named by the app id): the image it was
// created from, its process environment, whether its task runs and whether
// it was stopped explicitly. Present is false when there is none.
func (c *Client) AppState(ctx context.Context, app string) (services.AppContainerState, error) {
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, app)
	if errdefs.IsNotFound(err) {
		return services.AppContainerState{}, nil
	}
	if err != nil {
		return services.AppContainerState{}, fmt.Errorf("loading container %q: %w", app, err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return services.AppContainerState{}, fmt.Errorf("reading container %q: %w", app, err)
	}
	st := services.AppContainerState{SecretContentID: info.Labels[secretContentLabel], Image: info.Image, Present: true, StoppedByUser: info.Labels[labelKeyStoppedByUser] == "true"}
	if spec, err := ctr.Spec(ctx); err == nil && spec.Process != nil {
		st.Env = spec.Process.Env
	}
	if task, err := ctr.Task(ctx, nil); err == nil {
		s, err := task.Status(ctx)
		st.Running = err == nil && s.Status == containerd.Running
	}
	return st, nil
}

// ReleasesInUse lists the release ids of app's releases that a container
// was created from, so pruning superseded releases never takes one from
// under its app.
func (c *Client) ReleasesInUse(ctx context.Context, app string) ([]string, error) {
	ctrs, err := c.client.ContainerService().List(c.withNamespace(ctx), fmt.Sprintf("labels.%q", labelKeyAppID))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	return releasesInUse(ctrs, app), nil
}

func releasesInUse(ctrs []containers.Container, app string) []string {
	var used []string
	for _, ctr := range ctrs {
		rest, ok := strings.CutPrefix(ctr.Image, services.ReleaseImagePrefix+app+":")
		if ok && !slices.Contains(used, rest) {
			used = append(used, rest)
		}
	}
	return used
}

func releaseApps(ctrs []containers.Container, app string, keep []string) []string {
	var apps []string
	for _, ctr := range ctrs {
		if owner := ctr.Labels[labelKeyAppID]; removableRelease(ctr.Image, app, keep) && !slices.Contains(apps, owner) {
			apps = append(apps, owner)
		}
	}
	return apps
}

// DeleteReleaseImages deletes the removable release images and collects
// their content and their layer snapshots before returning, so no decrypted
// layer stays on disk. c.mu keeps a create from reusing a layer between its
// root's release and the collection (ponytail: a create waits out the GC
// pass; release only around the label update if that stall shows).
func (c *Client) DeleteReleaseImages(ctx context.Context, app string, keep []string) error {
	ctx = c.withNamespace(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	is := c.client.ImageService()
	if err := c.releaseLayerRoots(ctx, is, app, keep); err != nil {
		return err // the images stay, so the retry finds their layers again
	}
	return deleteReleaseImages(ctx, is, c.logger, app, keep)
}

// releaseLayerRoots drops the gc.root label UnpackImage puts on a layer
// snapshot from the layers of the removable releases that no other image
// uses, so the image delete's collection takes them. A container on one keeps
// it through containerd's parent reference. An image whose layers cannot be
// read is logged and skipped, and the rest is still released: its layers are
// unknown, but a container on it keeps its chain through the parent
// reference, and an image whose content is readable to containerd keeps its
// own through that content's references (ponytail: an image wendy unpacked
// whose config alone is unreadable and whose top layer is a removed one can
// lose that layer; it cannot start a container without its config anyway).
func (c *Client) releaseLayerRoots(ctx context.Context, is images.Store, app string, keep []string) error {
	imgs, err := is.List(ctx)
	if err != nil {
		return fmt.Errorf("listing images: %w", err)
	}
	removed, kept := map[string]bool{}, map[string]bool{}
	for _, img := range imgs {
		diffIDs, err := containerd.NewImage(c.client, img).RootFS(ctx)
		if removableRelease(img.Name, app, keep) {
			if err != nil { // its content is gone: its layers cannot be found
				c.logger.Warn("Cannot release a removed release's layers: its image is unreadable", zap.String("image", img.Name), zap.Error(err))
				continue
			}
			for _, id := range layerChainIDs(diffIDs) {
				removed[id] = true
			}
			continue
		}
		if err != nil {
			c.logger.Warn("Releasing removed releases' layers without checking an unreadable image", zap.String("image", img.Name), zap.Error(err))
			continue
		}
		for _, id := range layerChainIDs(diffIDs) {
			kept[id] = true
		}
	}
	sn := c.client.SnapshotService(c.snapshotter)
	for id := range removed {
		if kept[id] {
			continue
		}
		info, err := sn.Stat(ctx, id)
		if errdefs.IsNotFound(err) || (err == nil && info.Labels[labelKeyGCRoot] == "") {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading layer snapshot %s: %w", id, err)
		}
		info.Labels = labelsWithout(info.Labels, labelKeyGCRoot)
		if _, err := sn.Update(ctx, info, "labels"); err != nil {
			return fmt.Errorf("releasing layer snapshot %s: %w", id, err)
		}
	}
	return nil
}

func deleteReleaseImages(ctx context.Context, is images.Store, logger *zap.Logger, app string, keep []string) error {
	imgs, err := is.List(ctx)
	if err != nil {
		return fmt.Errorf("listing images: %w", err)
	}
	var errs []error
	for _, img := range imgs {
		if !removableRelease(img.Name, app, keep) {
			continue
		}
		if err := is.Delete(ctx, img.Name, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("deleting release image %q: %w", img.Name, err))
			continue
		}
		logger.Info("Removed registry release", zap.String("name", img.Name))
	}
	return errors.Join(errs...)
}
