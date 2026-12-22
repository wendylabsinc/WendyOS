package containerd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	containerd "github.com/containerd/containerd/v2/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/logfields"
	"github.com/wendylabsinc/wendy/go/internal/agent/lteverify"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// LTEAppVerifier proves, by platform code signing, that an image is the
// Wendy-built LTE app (wendy-lte-service). A nil error is that proof;
// anything else is not.
type LTEAppVerifier interface {
	PrepareLTEApp(ctx context.Context, imageDigest string) error
	VerifyLTEApp(ctx context.Context, appID, serviceName, imageDigest string) error
}

// NewLTEAppVerifier binds verification to this client's local content store.
func (c *Client) NewLTEAppVerifier(configPath string, enrolledHost func() string) LTEAppVerifier {
	return lteverify.NewRuntime(configPath, enrolledHost, c.client.ContentStore())
}

// labelKeyLTEWithheld marks a container that was refused the lte-modem
// capability at launch. It can only deny: restore never grants on a label.
const labelKeyLTEWithheld = "sh.wendy/lte-modem.withheld"

// persistVolumeRoot is where the persist entitlement's volumes live (see
// oci.applyPersist); other services and apps can name the same volume.
const persistVolumeRoot = "/var/lib/wendy/volumes"

// gateLTE drops the lte-modem capability unless the container is a verified
// launch of the LTE app: the verifier proves its image, the image is still
// the one installed, and it was launched as the image itself (launch nil).
// The entitlement, the app ID and the labels are claims, not proof.
func (c *Client) gateLTE(ctx context.Context, appID, serviceName, createdDigest, installedDigest string, launch error, capabilities []string) []string {
	if !slices.Contains(capabilities, services.SystemAPICapabilityLTEModem) {
		return capabilities
	}
	err := launch
	switch {
	case err != nil:
	case createdDigest == "" || createdDigest != installedDigest:
		err = fmt.Errorf("installed image %q is not the image %q the container was created from", installedDigest, createdDigest)
	case c.lteAppVerifier == nil:
		err = errors.New("no LTE app verifier is configured")
	default:
		err = c.lteAppVerifier.VerifyLTEApp(c.withNamespace(ctx), appID, serviceName, createdDigest)
	}
	if err == nil {
		return capabilities
	}
	c.logger.Warn("lte-modem capability withheld: not a verified launch of the LTE app",
		zap.String(logfields.AppID, appID), zap.String("service", serviceName), zap.Error(err))
	return slices.DeleteFunc(slices.Clone(capabilities), func(s string) bool { return s == services.SystemAPICapabilityLTEModem })
}

func markLTEWithheld(labels map[string]string, entitlements []appconfig.Entitlement, granted []string) {
	if entitlementsContain(entitlements, appconfig.EntitlementLTEModem) && !slices.Contains(granted, services.SystemAPICapabilityLTEModem) {
		labels[labelKeyLTEWithheld] = "true"
	}
}

// lteLaunch is how a container was started, as its spec records it.
type lteLaunch struct {
	args, env    []string
	cwd          string
	mountSources []string
	isolation    string
}

// problem reports what makes the launch other than the image's own: a
// command, arguments or working directory of the deployment's, environment
// the image does not set and the agent does not set either, a persistent
// volume another service can write, or namespaces shared with siblings.
func (l lteLaunch) problem(image ocispec.ImageConfig) error {
	if appconfig.IsSharedNamespaceIsolation(l.isolation) {
		return fmt.Errorf("isolation %q shares namespaces with sibling services", l.isolation)
	}
	if !slices.Equal(l.args, containerArgs("", nil, image)) {
		return errors.New("the command is not the image's")
	}
	cwd := image.WorkingDir
	if cwd == "" {
		cwd = "/"
	}
	if l.cwd != cwd {
		return errors.New("the working directory is not the image's")
	}
	for _, source := range l.mountSources {
		if source == persistVolumeRoot || strings.HasPrefix(source, persistVolumeRoot+"/") {
			return errors.New("a persistent volume is mounted")
		}
	}
	for _, kv := range l.env {
		if slices.Contains(image.Env, kv) || slices.Contains(fallbackContainerEnv, kv) {
			continue
		}
		key, _, _ := strings.Cut(kv, "=")
		// WENDY_* is reserved to the agent (appconfig.ReservedEnvPrefixes);
		// ROS 2 and OpenTelemetry names are the agent's too, and a
		// deployment that sets them is refused at launch (lteLaunchAtCreate).
		if strings.HasPrefix(key, "WENDY_") || appconfig.IsAgentEnvName(key) {
			continue
		}
		return fmt.Errorf("environment variable %q is not the image's", key)
	}
	return nil
}

// lteLaunchAtCreate checks a launch before it starts: the request may
// override nothing, and the spec it produced must be the image's own.
func lteLaunchAtCreate(req *agentpb.CreateContainerRequest, appCfg *appconfig.AppConfig, spec *localoci.Spec, image ocispec.ImageConfig) error {
	switch {
	case req.GetCmd() != "" || len(req.GetUserArgs()) > 0:
		return errors.New("the deployment overrides the command")
	case req.GetWorkingDir() != "":
		return errors.New("the deployment overrides the working directory")
	case len(req.GetEnv()) > 0:
		return errors.New("the deployment sets environment variables")
	case appCfg.Debug:
		return errors.New("debug mode wraps the command")
	}
	return launchOfLocalSpec(spec, map[string]string{labelKeyIsolation: appCfg.Isolation}).problem(image)
}

// restoredLTELaunch reads, for an Agent restart, the digest the container's
// image resolves to now and what is wrong with its recorded launch. Only
// containers entitled to lte-modem are read.
func (c *Client) restoredLTELaunch(ctx context.Context, ctr containerd.Container, labels map[string]string) (string, error) {
	if !entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementLTEModem) {
		return "", nil
	}
	if labels[labelKeyLTEWithheld] != "" {
		return "", errors.New("withheld at launch")
	}
	image, err := ctr.Image(ctx)
	if err != nil {
		return "", fmt.Errorf("image: %w", err)
	}
	imageSpec, err := image.Spec(ctx)
	if err != nil {
		return "", fmt.Errorf("image config: %w", err)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return "", fmt.Errorf("container spec: %w", err)
	}
	return image.Target().Digest.String(), launchOfSpec(spec, labels).problem(imageSpec.Config)
}

// recreatedLTELabels rechecks the LTE grant of a container about to be
// recreated from its stored spec on image: see recheckLTEGrant.
func (c *Client) recreatedLTELabels(ctx context.Context, labels map[string]string, image containerd.Image, launch lteLaunch) map[string]string {
	if !entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementLTEModem) {
		return labels
	}
	var problem error
	if imageSpec, err := image.Spec(ctx); err != nil {
		problem = fmt.Errorf("image config: %w", err)
	} else {
		problem = launch.problem(imageSpec.Config)
	}
	return c.recheckLTEGrant(ctx, labels, image.Target().Digest.String(), problem)
}

func launchOfSpec(spec *specs.Spec, labels map[string]string) lteLaunch {
	l := lteLaunch{isolation: labels[labelKeyIsolation]}
	if spec.Process != nil {
		l.args, l.env, l.cwd = spec.Process.Args, spec.Process.Env, spec.Process.Cwd
	}
	for _, m := range spec.Mounts {
		l.mountSources = append(l.mountSources, filepath.Clean(m.Source))
	}
	return l
}

// recheckLTEGrant is gateLTE for a container recreated from its stored spec
// and the image it resolves to now (orphan recovery): it returns the labels
// to recreate it with. Unless it is still a verified launch, the service's
// lte-modem grant is revoked, live streams included, and the container is
// marked withheld so restore cannot grant it again.
func (c *Client) recheckLTEGrant(ctx context.Context, labels map[string]string, installedDigest string, launch error) map[string]string {
	entitlements := parseEntitlementsFromAnnotations(labels)
	if !entitlementsContain(entitlements, appconfig.EntitlementLTEModem) || labels[labelKeyLTEWithheld] != "" {
		return labels
	}
	appID, serviceName := labels[labelKeyAppID], labels[labelKeyServiceName]
	capabilities := systemAPICapabilities(entitlements)
	granted := c.gateLTE(ctx, appID, serviceName, labels[labelKeyImageDigest], installedDigest,
		launch, capabilities)
	if slices.Contains(granted, services.SystemAPICapabilityLTEModem) {
		return labels
	}
	if c.systemAPISocketProvider != nil {
		if len(granted) == 0 {
			c.systemAPISocketProvider.Release(appID, serviceName)
		} else if _, err := c.systemAPISocketProvider.Ensure(appID, serviceName, granted); err != nil {
			// Ensure failing leaves the old grant: drop the service instead.
			c.systemAPISocketProvider.Release(appID, serviceName)
		}
	}
	marked := maps.Clone(labels)
	marked[labelKeyLTEWithheld] = "true"
	return marked
}

// LaunchPID is the init process of the app service's running container: the
// process the verified launch started.
func (c *Client) LaunchPID(appID, serviceName string) (int32, error) {
	ctx := c.withNamespace(context.Background())
	ctr, err := c.client.LoadContainer(ctx, ContainerName(appID, serviceName))
	if err != nil {
		return 0, err
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return 0, err
	}
	st, err := task.Status(ctx)
	if err != nil {
		return 0, err
	}
	if st.Status != containerd.Running {
		return 0, fmt.Errorf("task is %s", st.Status)
	}
	return int32(task.Pid()), nil
}

// lteLaunchRechecker is the socket manager's optional capability to end LTE
// streams whose container is no longer running (see
// services.AppSystemAPISocketManager.RecheckLaunches).
type lteLaunchRechecker interface {
	RecheckLaunches(appID string)
}

// recheckLTELaunchesOf runs after a container's task exits.
func (c *Client) recheckLTELaunchesOf(ctx context.Context, containerID string) {
	if _, ok := c.systemAPISocketProvider.(lteLaunchRechecker); !ok || c.client == nil {
		return
	}
	ctr, err := c.client.LoadContainer(c.withNamespace(ctx), containerID)
	if err != nil {
		return
	}
	labels, err := ctr.Labels(c.withNamespace(ctx))
	if err != nil || !entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementLTEModem) {
		return
	}
	c.recheckLTELaunches(labels[labelKeyAppID])
}

// recheckLTELaunches runs after containers of the app stop.
func (c *Client) recheckLTELaunches(appID string) {
	if r, ok := c.systemAPISocketProvider.(lteLaunchRechecker); ok {
		r.RecheckLaunches(appID)
	}
}

func launchOfLocalSpec(spec *localoci.Spec, labels map[string]string) lteLaunch {
	l := lteLaunch{isolation: labels[labelKeyIsolation]}
	if spec.Process != nil {
		l.args, l.env, l.cwd = spec.Process.Args, spec.Process.Env, spec.Process.Cwd
	}
	for _, m := range spec.Mounts {
		l.mountSources = append(l.mountSources, filepath.Clean(m.Source))
	}
	return l
}

var _ lteLaunchRechecker = (*services.AppSystemAPISocketManager)(nil)
