package remotebuild

import (
	"context"
	"fmt"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"slices"
	"strings"
)

// SelectHost resolves a caller override before consulting saved settings.
// An empty selection is the local builder.
func SelectHost(explicit string, saved func() (string, error)) (string, error) {
	if host := strings.TrimSpace(explicit); host != "" || saved == nil {
		return host, nil
	}
	return saved()
}

// InstallHint is the remedy for a Linux build host with no BuildKit
// daemon. One string, so the run preflight and `build-host status` name the
// same daemon and the same socket the agent looks for.
const InstallHint = "run `wendy device build-host enable --device <build-host>` to start it on WendyOS, or install buildkitd there and start it on unix:///run/buildkit/buildkitd.sock"

// InternetRemedy names the fix for a build host with no internet.
//
// device is pasted into a command line, so a display name that is not a
// selector -- a cloud device shown as "Spark 3 [asset 472]", or none at all --
// becomes a placeholder rather than a command that would select nothing.
func InternetRemedy(device string) string {
	if device == "" || strings.ContainsAny(device, " []") {
		device = "<device>"
	}
	return fmt.Sprintf("connect it with `wendy device wifi connect --device %s`, or plug in ethernet", device)
}

// InternetNotice is the warning for a build host that reports it
// cannot reach the internet, or "" when it can, or when its agent predates the
// check and so reported nothing either way.
//
// A warning and not a refusal: a build whose layers are all cached, or whose
// base images come from a registry on the local network, still works. But the
// usual build pulls a base image, and without this it fails minutes in, on the
// first layer that is not cached, with an error about DNS that does not say
// the device is offline.
func InternetNotice(host string, resp *agentpbv2.GetBuildCapabilitiesResponse) string {
	if !resp.GetInternetCheckSupported() || resp.GetInternetReachable() {
		return ""
	}
	reason := ""
	if detail := resp.GetInternetDetail(); detail != "" {
		reason = " (" + detail + ")"
	}
	return fmt.Sprintf("%s reports no internet access%s, so it cannot pull base images; the build will fail unless every layer is already cached there or comes from a local registry. To fix it, %s.",
		host, reason, InternetRemedy(host))
}

// CheckHost refuses a build host before any context is
// transferred. Every failure names the host, and none falls back to a local
// build: a long build the developer believed was running on the Spark is worse
// than an error.
func CheckHost(host string, resp *agentpbv2.GetBuildCapabilitiesResponse, platform string, notify func(string)) error {
	if notify == nil {
		notify = func(string) {}
	}
	if !resp.GetBuilderEnabled() {
		return fmt.Errorf("%s is not configured as a build host; run `wendy device build-host enable --device <build-host>` to enable it, or omit --build-host to build locally", host)
	}
	// Before the refusals below, not after: a host with no internet cannot
	// install the BuildKit they ask for either, and that is the reason to see.
	if notice := InternetNotice(host, resp); notice != "" {
		notify(notice)
	}
	if !resp.GetBuildkitAvailable() {
		// On darwin this is a design fact, not a misconfiguration: the Mac agent
		// runs Linux containers through Apple Container, which has no BuildKit
		// underneath. Saying so stops it reading as a bug to be fixed.
		if strings.EqualFold(resp.GetOs(), "darwin") {
			return fmt.Errorf("%s has no BuildKit daemon: macOS hosts run containers through Apple Container, which has no BuildKit underneath, so a Mac cannot be a build host", host)
		}
		return fmt.Errorf("%s is enabled as a build host but has no BuildKit daemon; %s, or omit --build-host to build locally", host, InstallHint)
	}
	if err := checkBuildkitRootSpace(host, resp, notify); err != nil {
		return err
	}
	if slices.Contains(resp.GetNativePlatforms(), platform) {
		return nil
	}
	if slices.Contains(resp.GetEmulatedPlatforms(), platform) {
		notify(fmt.Sprintf("%s builds %s under emulation; expect it to be slower than a native build", host, platform))
		return nil
	}
	return fmt.Errorf("%s cannot build %s: it builds %s natively and emulates %s",
		host, platform,
		Platforms(resp.GetNativePlatforms()),
		Platforms(resp.GetEmulatedPlatforms()))
}

// Prepare offers to enable remote builds before validating the host.
// A nil confirmation function leaves a disabled host unchanged.
func Prepare(ctx context.Context, service agentpbv2.WendyBuildServiceClient, host, platform string, confirm func(string) (bool, error), notify func(string)) (*agentpbv2.GetBuildCapabilitiesResponse, error) {
	caps, err := service.GetBuildCapabilities(ctx, &agentpbv2.GetBuildCapabilitiesRequest{})
	if err != nil {
		return nil, fmt.Errorf("querying build host %s: %w", host, err)
	}
	if !caps.GetBuilderEnabled() && confirm != nil {
		accepted, err := confirm(fmt.Sprintf("%s is not configured as a build host. Enable it to accept remote builds?", host))
		if err != nil {
			return nil, err
		}
		if accepted {
			resp, err := service.SetBuildHostEnabled(ctx, &agentpbv2.SetBuildHostEnabledRequest{Enabled: true})
			if err != nil {
				return nil, fmt.Errorf("enabling build host %s: %w", host, err)
			}
			if !resp.GetEnabled() {
				return nil, fmt.Errorf("%s did not enable the builder role", host)
			}
			caps, err = service.GetBuildCapabilities(ctx, &agentpbv2.GetBuildCapabilitiesRequest{})
			if err != nil {
				return nil, fmt.Errorf("querying build host %s after enabling it: %w", host, err)
			}
		}
	}
	if err := CheckHost(host, caps, platform, notify); err != nil {
		return nil, err
	}
	return caps, nil
}

func Platforms(platforms []string) string {
	if len(platforms) == 0 {
		return "nothing"
	}
	return strings.Join(platforms, ", ")
}

// Thresholds for the build host's BuildKit cache directory.
//
// A cache is not incidental: an edge image that compiles a TensorRT engine
// writes gigabytes, and the cache is designed to grow rather than to be
// reclaimed. These numbers are about the FILESYSTEM the cache sits on, not the
// size of one build.
const (
	// Below this, refuse. A build that fills the filesystem it is writing to is
	// not a failed build -- on an image-based OS that filesystem is the one the
	// device boots from, so the outcome is a damaged device. Measured case: a
	// Jetson AGX Thor whose default cache location had 4.6 GB free on the A/B
	// rootfs, beside a data partition with 862 GB.
	MinFreeBytes = 8 << 30 // 8 GiB
	// Between the two, build but say so. Plenty of real images fit; the point is
	// that the operator finds out before the disk does.
	WarnFreeBytes = 25 << 30 // 25 GiB
)

// checkBuildkitRootSpace refuses, or warns about, a build host whose BuildKit
// cache is on a filesystem too small to hold one.
//
// An older agent reports no support bit and preserves the pre-existing behavior.
// Once an agent advertises support, however, missing data is an inspection
// failure and cannot be treated as evidence that the cache filesystem is safe.
func checkBuildkitRootSpace(host string, resp *agentpbv2.GetBuildCapabilitiesResponse, notify func(string)) error {
	warning, err := AssessSpace(host, resp)
	if err != nil {
		return err
	}
	if warning != "" {
		notify(warning)
	}
	return nil
}

// AssessSpace contains the policy separately from terminal output,
// making the refusal and warning boundaries directly testable.
func AssessSpace(host string, resp *agentpbv2.GetBuildCapabilitiesResponse) (string, error) {
	if !resp.GetBuildkitRootInspectionSupported() {
		// An older agent predates these fields. Preserve the behavior that worked
		// before this safety check rather than turning a CLI update into an outage.
		return "", nil
	}
	root, free := resp.GetBuildkitRoot(), resp.GetBuildkitRootFreeBytes()
	if root == "" || resp.GetBuildkitRootTotalBytes() == 0 {
		return "", fmt.Errorf("%s could not verify where its BuildKit cache is stored or how much space it has; inspect the running buildkitd configuration, restart it, and retry, or build elsewhere", host)
	}
	if free < MinFreeBytes {
		return "", fmt.Errorf(
			"%s keeps its BuildKit cache in %s, which has only %s free; a build cache there would fill that filesystem. Point buildkitd at a larger partition with --root (or add `root = \"/data/buildkit/root\"` to its active TOML configuration) and restart it, or build elsewhere",
			host, root, FormatBytes(free))
	}
	if free < WarnFreeBytes {
		return fmt.Sprintf("%s keeps its BuildKit cache in %s, with %s free; a large image build may exhaust it",
			host, root, FormatBytes(free)), nil
	}
	return "", nil
}

// FormatBytes renders a byte count at GiB/MiB granularity, which is the scale
// these messages are about.
func FormatBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/float64(1<<20))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
