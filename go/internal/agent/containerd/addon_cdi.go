package containerd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	containerd "github.com/containerd/containerd/v2/client"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/cdi"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// applyAddonCDI grants the driver add-on devices the app names. One that cannot
// be granted is an error: an app silently lacking it fails later, and worse.
func applyAddonCDI(spec *localoci.Spec, appCfg *appconfig.AppConfig) error {
	var names []string
	for _, ent := range appCfg.Entitlements {
		if ent.Type == appconfig.EntitlementDevice {
			// An older agent stored the entitlement without its names.
			if len(ent.CDI) == 0 {
				return fmt.Errorf("%w: the device entitlement names no CDI device; deploy the app again", ErrDeviceUnavailable)
			}
			names = append(names, ent.CDI...)
		}
	}
	// An app and its service may name the same device.
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if !cdi.AddonSpecsSupported() {
			return fmt.Errorf("%w: CDI device %s is not available: this WendyOS image does not support driver devices; update the OS (wendy os update)",
				ErrDeviceUnavailable, name)
		}
		if err := cdi.GrantAddonDevices(spec, name); err != nil {
			return fmt.Errorf("%w: CDI device %s is not available: %w; is the driver add-on installed and its hardware present?",
				ErrDeviceUnavailable, name, err)
		}
	}
	return nil
}

// refreshAddonCDIForStart grants an app's add-on devices again from the specs
// active now, as an add-on can change or go away after the app was created.
func (c *Client) refreshAddonCDIForStart(ctx context.Context, container containerd.Container, appName string, labels map[string]string) error {
	appCfg := &appconfig.AppConfig{Entitlements: parseEntitlementsFromAnnotations(labels)}
	if !appCfg.HasEntitlement(appconfig.EntitlementDevice) {
		return nil
	}
	info, err := container.Info(ctx)
	if err != nil {
		return fmt.Errorf("loading device policy for %q: %w", appName, err)
	}
	var spec localoci.Spec
	if info.Spec != nil {
		if err := json.Unmarshal(info.Spec.GetValue(), &spec); err != nil {
			return fmt.Errorf("decoding device policy for %q: %w", appName, err)
		}
	}
	if spec.Process == nil || spec.Linux == nil || spec.Linux.Resources == nil {
		return fmt.Errorf("missing device policy for %q", appName)
	}

	before := spec.Annotations[cdi.AddonEditsAnnotation]
	if err := cdi.RemoveAddonDevices(&spec); err != nil {
		return fmt.Errorf("%w: cannot restore the previous device policy for %q: %v; deploy the app again", ErrDeviceUnavailable, appName, err)
	}
	// Another device's stored number may be the add-on device's number now.
	// Best effort: only GPU, NPU and camera apps are refused over a failed repair.
	repaired := localoci.RefreshHostDeviceNumbers(&spec).Changed()
	if err := applyAddonCDI(&spec, appCfg); err != nil {
		return err
	}
	if !repaired && spec.Annotations[cdi.AddonEditsAnnotation] == before {
		return nil
	}
	specJSON, err := marshalRefreshedCDISpec(info.Spec.GetValue(), &spec, true)
	if err == nil {
		err = c.persistSpecJSON(ctx, container, info, specJSON)
	}
	if err != nil {
		return fmt.Errorf("persisting driver add-on devices for %q: %w", appName, err)
	}
	c.logger.Info("Refreshed driver add-on devices before start", zap.String("app_name", appName))
	return nil
}
