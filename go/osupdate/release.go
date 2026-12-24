package osupdate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/osimage"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	UnsupportedMessage      = "This setup cannot be updated with wendy os update. Use this machine’s normal OS update tools instead. To use WendyOS OTA updates, install WendyOS on supported hardware with wendy os install."
	LinuxUnsupportedMessage = "This Linux host has wendy-agent installed, but it cannot be updated with WendyOS OTA artifacts. Use the Linux distribution’s package manager, such as apt, dnf, or pacman, to update this machine."
	MissingUpdaterMessage   = "This WendyOS image does not support OTA updates because the wendyos-update engine was not found on the device. Reinstall or upgrade to a WendyOS image with OTA support."
)

// firstWendyOSUpdateVersion is the first WendyOS release whose OTA update system
// is incompatible with the pre-0.17.0 stack. A device older than this cannot be
// updated over the air — its update backend does not understand the new
// artifact format — and must be reflashed with `wendy os install`.
const firstWendyOSUpdateVersion = "0.17.0"

// ValidateIdentity checks whether the device is a WendyOS update target.
func ValidateIdentity(versionResp *agentpb.GetAgentVersionResponse) error {
	if IsTarget(versionResp) {
		return nil
	}
	if osIsLinuxFamily(versionResp.GetOs()) {
		return errors.New(LinuxUnsupportedMessage)
	}
	return errors.New(UnsupportedMessage)
}

// osIsLinuxFamily reports whether the agent's reported OS is a Linux
// distribution. Since #1136 the agent reports the /etc/os-release ID (e.g.
// "ubuntu", "wendyos") instead of "linux", so equality with "linux" no longer
// identifies Linux hosts. Only darwin and windows agents are non-Linux; an
// empty/unknown OS is treated as non-Linux so it gets the generic message.
func osIsLinuxFamily(agentOS string) bool {
	switch agentOS {
	case "", "darwin", "windows":
		return false
	default:
		return true
	}
}

// ValidateTarget also requires an advertised updater.
func ValidateTarget(versionResp *agentpb.GetAgentVersionResponse) error {
	if err := ValidateIdentity(versionResp); err != nil {
		return err
	}
	if !HasBackend(versionResp) {
		return errors.New(MissingUpdaterMessage)
	}
	return nil
}

// RequireReflashableVersion returns a reflash-guidance error when the device's
// current WendyOS version predates firstWendyOSUpdateVersion, whose OTA format
// the older update stack cannot apply. Both `wendy os update` and
// `wendy device update` call it before attempting any OTA, so a stranded device
// is refused loudly instead of failing mid-stream.
//
// It fails open: the "WendyOS-" display prefix is stripped, and a dev build (see
// version.IsDev) or an empty/unparseable version is allowed through. Only a
// version that clearly parses as older than 0.17.0 is blocked, so dev/CI images
// are never stranded. CompareVersions splits on "."/"-", so "0.16.0-nightly"
// sorts below 0.17.0 (blocked) while "0.17.0-nightly" sorts at/above it (allowed).
func RequireReflashableVersion(osVersion string) error {
	normalized := strings.TrimPrefix(osVersion, "WendyOS-")
	if normalized == "" || version.IsDev(normalized) {
		return nil
	}
	if version.CompareVersions(normalized, firstWendyOSUpdateVersion) < 0 {
		return fmt.Errorf(
			"this device runs WendyOS %s. WendyOS %s introduces a new update system "+
				"with no backward compatibility, so it cannot be updated over the air.\n"+
				"Reflash it with `wendy os install` to continue receiving updates.",
			normalized, firstWendyOSUpdateVersion)
	}
	return nil
}

// HasBackend reports whether the device advertises an OS update backend the
// agent can drive: the in-house wendyos-update engine. Both `wendy os update`
// and `wendy device update` gate their OS-update step on this, so the two
// paths cannot drift on which backends count.
func HasBackend(versionResp *agentpb.GetAgentVersionResponse) bool {
	return slices.Contains(versionResp.GetFeatureset(), "wendyos-update")
}

// requiredOTAFeatureForArtifact maps an artifact URL to the featureset entry of
// the only backend that can install it: .wendy → "wendyos-update", "" when the
// extension is unknown. Mirrors the agent's requiredUpdaterForArtifact.
func requiredOTAFeatureForArtifact(artifactURL string) string {
	path := artifactURL
	if u, err := url.Parse(artifactURL); err == nil && u.Path != "" {
		path = u.Path
	}
	if strings.HasSuffix(path, ".wendy") {
		return "wendyos-update"
	}
	return ""
}

// StackMismatch reports whether the artifact's OTA stack is one the
// device cannot run, so the CLI can explain the situation instead of offering
// an update that is guaranteed to fail on the device. A device that advertises
// a featureset without the required backend is on an image that predates the
// wendyos-update stack: its partition layout is incompatible, so no OTA can
// cross it and the device must be reflashed. Devices that advertise no
// featureset at all are left to the agent's own selection error (older agents
// predate the featureset entries).
func StackMismatch(versionResp *agentpb.GetAgentVersionResponse, artifactURL string) error {
	required := requiredOTAFeatureForArtifact(artifactURL)
	if required == "" || len(versionResp.GetFeatureset()) == 0 || slices.Contains(versionResp.GetFeatureset(), required) {
		return nil
	}
	return errors.New("this OS update uses the wendyos-update stack, which this device does not support " +
		"(its image predates the wendyos-update stack, and the partition layout is incompatible); " +
		"reflash the device with a current WendyOS image to continue receiving OS updates")
}

// IsTarget reports whether the device is a WendyOS OTA target. The
// signals are WendyOS-specific and authoritative on their own: a "WendyOS-" os
// version (from /etc/wendyos/version.txt) or a device type (from
// /etc/wendyos/device-type), neither of which is ever present on a non-WendyOS
// host. It deliberately does NOT gate on the reported OS, which since #1136 is
// the os-release ID (e.g. "wendyos"), not "linux".
func IsTarget(versionResp *agentpb.GetAgentVersionResponse) bool {
	return strings.HasPrefix(versionResp.GetOsVersion(), "WendyOS-") ||
		versionResp.GetDeviceType() != ""
}

// AlreadyCurrent reports whether the device's current OS version is at or
// ahead of the latest available version. The "WendyOS-" display prefix is
// stripped before comparing so that "WendyOS-0.10.4" and "0.12.0-nightly"
// compare correctly. Returns false when either version is unknown. A nightly or
// PR image reports its release's version, so its build label decides: --nightly
// compares it with a nightly key, and stable replaces it (ReplacedByRelease).
func AlreadyCurrent(currentOSVersion string, label string, latestVersion string, nightly bool) bool {
	if currentOSVersion == "" || latestVersion == "" {
		return false
	}
	switch {
	case nightly && label != "" && strings.HasPrefix(latestVersion, "nightly-"):
		return label == latestVersion
	case !nightly && ReplacedByRelease(currentOSVersion, label, latestVersion):
		return false
	}
	normalized := strings.TrimPrefix(currentOSVersion, "WendyOS-")
	return nightly && latestVersion == normalized ||
		!nightly && version.CompareVersions(latestVersion, normalized) <= 0
}

// ReplacedByRelease reports whether the stable channel replaces the device's
// image with release latest: a nightly or PR image of that release or an older
// one. A newer image is never taken back to an older release.
func ReplacedByRelease(osVersion string, label string, latest string) bool {
	normalized := strings.TrimPrefix(osVersion, "WendyOS-")
	return label != "" && label != normalized && version.CompareVersions(latest, normalized) >= 0
}

// Release describes the stable OTA selection and any update blockers.
type Release struct {
	DeviceType    string `json:"deviceType"`
	Installed     string `json:"installed"`
	Latest        string `json:"latest"`
	ArtifactURL   string `json:"artifactURL"`
	Available     bool   `json:"available"`
	Current       bool   `json:"current"`
	BlockedReason string `json:"blockedReason"`
}

// ReleaseIdentity reads the device identity an OS release check needs.
// It is the only step of the check that uses the device connection.
func ReleaseIdentity(ctx context.Context, client agentpb.WendyAgentServiceClient) (*agentpb.GetAgentVersionResponse, error) {
	probeCtx, cancelProbe := context.WithTimeout(ctx, 8*time.Second)
	info, err := client.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
	cancelProbe()
	if err != nil {
		return nil, err
	}
	if err := ValidateIdentity(info); err != nil {
		return nil, err
	}
	if info.GetDeviceType() == "" {
		return nil, errors.New("the device did not report its device type; automatic OS update checking is unavailable")
	}
	return info, nil
}

// ResolveRelease uses the stable OTA catalog and storage selection.
// It reads only public release metadata, so callers need not hold the device
// connection while it waits on the network. It never starts an update.
func ResolveRelease(ctx context.Context, info *agentpb.GetAgentVersionResponse) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	artifact, latest, err := osimage.LatestOTA(ctx, info.GetDeviceType(), info.GetStorageMedium(), false)
	if err != nil {
		return nil, err
	}
	result := &Release{
		DeviceType: info.GetDeviceType(), Installed: info.GetOsVersion(), Latest: latest, ArtifactURL: artifact,
		Current: AlreadyCurrent(info.GetOsVersion(), UpdateLabel(info), latest, false),
	}
	result.Available = result.Installed != "" && !result.Current
	if result.Installed == "" {
		result.BlockedReason = "The device did not report its installed OS version."
	} else if err := RequireReflashableVersion(result.Installed); err != nil {
		result.BlockedReason = err.Error()
	} else if err := StackMismatch(info, artifact); err != nil {
		result.BlockedReason = err.Error()
	}
	return result, nil
}

// UpdateLabel ignores legacy banners that may describe a different boot slot.
func UpdateLabel(info *agentpb.GetAgentVersionResponse) string {
	if slices.Contains(info.GetFeatureset(), "wendyos-build-id") {
		return info.GetOsBuild()
	}
	return ""
}
