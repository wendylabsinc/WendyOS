package commands

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func newOSCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "os",
		Short: "Manage the WendyOS operating system",
	}

	cmd.AddCommand(newOSUpdateCmd())
	cmd.AddCommand(newOSUpdateStatusCmd())
	cmd.AddCommand(newOSListDrivesCmd())
	addOSInstallCmd(cmd)
	addOSDownloadCmd(cmd)
	addOSCacheCmd(cmd)
	return cmd
}

const (
	osUpdateUnsupportedMessage      = "This setup cannot be updated with wendy os update. Use this machine’s normal OS update tools instead. To use WendyOS OTA updates, install WendyOS on supported hardware with wendy os install."
	linuxOSUpdateUnsupportedMessage = "This Linux host has wendy-agent installed, but it cannot be updated with WendyOS OTA artifacts. Use the Linux distribution’s package manager, such as apt, dnf, or pacman, to update this machine."
	wendyOSMissingUpdaterMessage    = "This WendyOS image does not support OTA updates because the wendyos-update engine was not found on the device. Reinstall or upgrade to a WendyOS image with OTA support."
)

// firstWendyOSUpdateVersion is the first WendyOS release whose OTA update system
// is incompatible with the pre-0.17.0 stack. A device older than this cannot be
// updated over the air — its update backend does not understand the new
// artifact format — and must be reflashed with `wendy os install`.
const firstWendyOSUpdateVersion = "0.17.0"

func validateOSUpdateIdentity(versionResp *agentpb.GetAgentVersionResponse) error {
	if isWendyOSUpdateTarget(versionResp) {
		return nil
	}
	if osIsLinuxFamily(versionResp.GetOs()) {
		return errors.New(linuxOSUpdateUnsupportedMessage)
	}
	return errors.New(osUpdateUnsupportedMessage)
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

func validateOSUpdateTarget(versionResp *agentpb.GetAgentVersionResponse) error {
	if err := validateOSUpdateIdentity(versionResp); err != nil {
		return err
	}
	if !hasOTABackend(versionResp) {
		return errors.New(wendyOSMissingUpdaterMessage)
	}
	return nil
}

// requireReflashableOSVersion returns a reflash-guidance error when the device's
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
func requireReflashableOSVersion(osVersion string) error {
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

// hasOTABackend reports whether the device advertises an OS update backend the
// agent can drive: the in-house wendyos-update engine. Both `wendy os update`
// and `wendy device update` gate their OS-update step on this, so the two
// paths cannot drift on which backends count.
func hasOTABackend(versionResp *agentpb.GetAgentVersionResponse) bool {
	return agentVersionHasFeature(versionResp, "wendyos-update")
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

// osUpdateStackMismatch reports whether the artifact's OTA stack is one the
// device cannot run, so the CLI can explain the situation instead of offering
// an update that is guaranteed to fail on the device. A device that advertises
// a featureset without the required backend is on an image that predates the
// wendyos-update stack: its partition layout is incompatible, so no OTA can
// cross it and the device must be reflashed. Devices that advertise no
// featureset at all are left to the agent's own selection error (older agents
// predate the featureset entries).
func osUpdateStackMismatch(versionResp *agentpb.GetAgentVersionResponse, artifactURL string) error {
	required := requiredOTAFeatureForArtifact(artifactURL)
	if required == "" || len(versionResp.GetFeatureset()) == 0 || agentVersionHasFeature(versionResp, required) {
		return nil
	}
	return errors.New("this OS update uses the wendyos-update stack, which this device does not support " +
		"(its image predates the wendyos-update stack, and the partition layout is incompatible); " +
		"reflash the device with a current WendyOS image to continue receiving OS updates")
}

// isWendyOSUpdateTarget reports whether the device is a WendyOS OTA target. The
// signals are WendyOS-specific and authoritative on their own: a "WendyOS-" os
// version (from /etc/wendyos/version.txt) or a device type (from
// /etc/wendyos/device-type), neither of which is ever present on a non-WendyOS
// host. It deliberately does NOT gate on the reported OS, which since #1136 is
// the os-release ID (e.g. "wendyos"), not "linux".
func isWendyOSUpdateTarget(versionResp *agentpb.GetAgentVersionResponse) bool {
	return strings.HasPrefix(versionResp.GetOsVersion(), "WendyOS-") ||
		versionResp.GetDeviceType() != ""
}

func agentVersionHasFeature(versionResp *agentpb.GetAgentVersionResponse, feature string) bool {
	for _, f := range versionResp.GetFeatureset() {
		if f == feature {
			return true
		}
	}
	return false
}

// osAlreadyCurrent reports whether the device's current OS version is at or
// ahead of the latest available version. The "WendyOS-" display prefix is
// stripped before comparing so that "WendyOS-0.10.4" and "0.12.0-nightly"
// compare correctly. Returns false when either version is unknown. A nightly or
// PR image reports its release's version, so its build label decides: --nightly
// compares it with a nightly key, and stable replaces it (replacedByRelease).
func osAlreadyCurrent(currentOSVersion string, build osBuild, latestVersion string, nightly bool) bool {
	if currentOSVersion == "" || latestVersion == "" {
		return false
	}
	switch {
	case nightly && build.label != "" && strings.HasPrefix(latestVersion, "nightly-"):
		return build.label == latestVersion
	case !nightly && replacedByRelease(currentOSVersion, build, latestVersion):
		return false
	}
	normalized := strings.TrimPrefix(currentOSVersion, "WendyOS-")
	return nightly && latestVersion == normalized ||
		!nightly && version.CompareVersions(latestVersion, normalized) <= 0
}

// osBuild is the build stamp a device reports for the WendyOS image it runs.
// The OS version names only the release an image is based on, so a nightly
// and an image built from a pull request report the same version as that
// release; the stamp tells them apart. Both parts are empty for an agent
// that predates the fields and for an image without a stamp.
type osBuild struct {
	// "pr-<N>", "nightly-<timestamp>", or the release version.
	label string
	// The Builder commit the image was built from, as a full hash.
	commit string
}

func osBuildOf(versionResp *agentpb.GetAgentVersionResponse) osBuild {
	return osBuild{label: versionResp.GetOsBuild(), commit: versionResp.GetOsCommit()}
}

// A banner from the shared /etc overlay can describe the other slot.
// Only the image's own label and commit can establish update identity.
func updateBuildOf(resp *agentpb.GetAgentVersionResponse) osBuild {
	build := osBuildOf(resp)
	if !agentVersionHasFeature(resp, "wendyos-build-id") {
		build.label = ""
	}
	return build
}

// osVersionWithBuild names the build beside the OS version, as in
// "WendyOS-0.21.0 (pr-343, a1b2c3d)". A release is stamped with its own
// version, which adds nothing, so it stays "WendyOS-0.21.0", as does a device
// that reports no build.
func osVersionWithBuild(osVersion string, build osBuild) string {
	if build.label != "" && build.label == strings.TrimPrefix(osVersion, "WendyOS-") {
		return osVersion
	}
	var parts []string
	if build.label != "" {
		parts = append(parts, build.label)
	}
	if commit := build.commit; commit != "" {
		if len(commit) > 7 {
			commit = commit[:7]
		}
		parts = append(parts, commit)
	}
	if len(parts) == 0 {
		return osVersion
	}
	return osVersion + " (" + strings.Join(parts, ", ") + ")"
}

// replacedByRelease reports whether the stable channel replaces the device's
// image with release latest: a nightly or PR image of that release or an older
// one. A newer image is never taken back to an older release.
func replacedByRelease(osVersion string, build osBuild, latest string) bool {
	normalized := strings.TrimPrefix(osVersion, "WendyOS-")
	return build.label != "" && build.label != normalized && version.CompareVersions(latest, normalized) >= 0
}

// Version order alone cannot distinguish a nightly from a newer stable release.
func agentAheadOfRelease(reported, release string) bool {
	return !version.IsDev(reported) && version.CompareVersions(release, reported) < 0
}

// installedOSBuild is the build label of the image an update installs: "pr-<N>"
// for a pull request whatever its manifest key, otherwise the manifest key.
func installedOSBuild(pr int, manifestKey string) string {
	if pr > 0 {
		return fmt.Sprintf("pr-%d", pr)
	}
	return manifestKey
}

// checkRequestedOSBuild compares the build a device reports after an update
// with the build that was asked for. want is empty when no particular build
// was asked for, and nothing is checked. It returns a line to print, empty
// when there is nothing to add, and an error when the device runs another
// build. An absent label on older agents only warns. A PR manifest that
// supplies an exact revision requires a matching image commit.
func checkRequestedOSBuild(want, running osBuild) (string, error) {
	switch {
	case want.commit != "" && running.commit == "":
		return fmt.Sprintf("Could not verify the Builder commit for %s. The agent did not report a commit.", want.label), errors.New("requested OS commit unverified")
	case want.commit != "" && running.commit != want.commit:
		return fmt.Sprintf("Expected Builder commit %q for %s, but the device reports %q.", want.commit, want.label, running.commit), errors.New("device is not running the requested OS commit")
	case want.label == "" || running.label == want.label:
		return "", nil
	case running.label == "":
		return fmt.Sprintf("Could not confirm that the device is running build %s: the device did not report its OS build. "+
			"Its agent may be too old to report it. Check BUILD_ID in /usr/lib/os-release.", want.label), nil
	default:
		return fmt.Sprintf("The device is not running build %s: it reports build %s. "+
				"Check `wendy os update-status` for the slot it booted.", want.label, running.label),
			errors.New("device is not running the requested OS build")
	}
}

// reportRunningOSBuild asks the agent the device runs now for its OS build and
// judges it against want with checkRequestedOSBuild, printing the line that
// returns. A device that cannot be reached fails the check: the build was asked
// for and nothing confirms it, unlike an agent that answers without a build.
func reportRunningOSBuild(ctx context.Context, prior *grpcclient.AgentConnection, want osBuild) error {
	if want == (osBuild{}) {
		return nil
	}
	running, err := readRunningOSBuild(ctx, prior)
	if err != nil {
		if errors.Is(err, errDeviceIdentityRefused) || ctx.Err() != nil {
			return err
		}
		fmt.Printf("Could not confirm that the device is running build %s: the device could not be reached (%v). "+
			"Run `wendy device info` once it is back to see its build.\n", want.label, err)
		return errors.New("could not reach the device to confirm the requested OS build")
	}
	note, err := checkRequestedOSBuild(want, running)
	if note != "" {
		fmt.Println(note)
	}
	return err
}

// readRunningOSBuild returns the OS build the device's agent reports. It tries
// again for a short while when the device cannot be reached, as the agent may
// still be restarting, but not when the device's identity is refused.
func readRunningOSBuild(ctx context.Context, prior *grpcclient.AgentConnection) (osBuild, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, err := dialOSUpdateAgent(callCtx, prior)
		var ver *agentpb.GetAgentVersionResponse
		if err == nil {
			ver, err = conn.AgentService.GetAgentVersion(callCtx, &agentpb.GetAgentVersionRequest{})
			conn.Close()
		}
		cancel()
		if err == nil {
			return updateBuildOf(ver), nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return osBuild{}, ctxErr
		}
		if errors.Is(err, errDeviceIdentityRefused) || time.Now().After(deadline) {
			return osBuild{}, err
		}
		select {
		case <-ctx.Done():
			return osBuild{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// osUpdateShouldSkipAlreadyCurrent reports whether `os update`'s auto-detect
// path should treat the device as already up to date and skip flashing. It
// never short-circuits for --pr requests (prNumber > 0): a PR's resolved
// version tag ("pr-N") is constant across rebuilds, so honoring
// osAlreadyCurrent there would silently no-op a re-test after pushing a new
// commit to the same PR and re-running `os update --pr N`. Non-PR behavior is
// unchanged — it defers entirely to osAlreadyCurrent.
func osUpdateShouldSkipAlreadyCurrent(prNumber int, currentOSVersion string, build osBuild, latestVersion string, nightly bool) bool {
	return prNumber == 0 && osAlreadyCurrent(currentOSVersion, build, latestVersion, nightly)
}

// osUpdateAction is the decision for the OS-update step of `device update`.
type osUpdateAction int

const (
	osActionAlreadyCurrent osUpdateAction = iota // device is already at/ahead of latest
	osActionApply                                // apply without prompting (--yes)
	osActionPrompt                               // interactive: ask the user
	osActionReportOnly                           // non-interactive, no --yes: report and skip
)

// decideOSUpdate chooses how the OS-update step behaves when a newer OS may be
// available. It is pure so it can be unit-tested; the caller is responsible for
// running the interactive prompt when the result is osActionPrompt. A --pr
// request (prNumber > 0) never resolves to osActionAlreadyCurrent: a PR's
// version tag ("pr-N") is constant across rebuilds, so treating a matching tag
// as current would silently no-op a re-test after a new push to the same PR
// (same rationale as osUpdateShouldSkipAlreadyCurrent, which implements the
// suppression).
func decideOSUpdate(prNumber int, currentOSVersion string, build osBuild, latestVersion string, nightly, assumeYes, interactive bool) osUpdateAction {
	if osUpdateShouldSkipAlreadyCurrent(prNumber, currentOSVersion, build, latestVersion, nightly) {
		return osActionAlreadyCurrent
	}
	switch {
	case assumeYes:
		return osActionApply
	case interactive:
		return osActionPrompt
	default:
		return osActionReportOnly
	}
}

func newOSUpdateCmd() *cobra.Command {
	var artifactURL string
	var nightly bool
	var prNumber int
	var noDrivers bool
	var driversDir string

	cmd := &cobra.Command{
		Use:   "update [artifact-path]",
		Short: "Update WendyOS on the target device",
		Long: `Update WendyOS using an OS update artifact. Provide a local file path or
directory as a positional argument, or use --artifact-url for a remote URL.

When a local file is provided, the CLI serves it via a temporary HTTP server
so the device can download it directly.

The device uses its in-house wendyos-update engine to apply the update.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			// Read before the manifest lookup fills in artifactURL.
			plainStable := !nightly && prNumber == 0 && artifactURL == "" && len(args) == 0

			// Determine the artifact URL: local path, remote URL, or manifest picker.
			if len(args) > 0 && artifactURL != "" {
				return fmt.Errorf("provide either a local artifact path or --artifact-url, not both")
			}

			if noDrivers && driversDir != "" {
				return fmt.Errorf("--no-drivers cannot be combined with --drivers-dir")
			}

			if prNumber > 0 {
				if len(args) > 0 || artifactURL != "" {
					return fmt.Errorf("--pr cannot be combined with a local artifact path or --artifact-url")
				}
				fmt.Fprintln(cmd.ErrOrStderr(), tui.WarningMessage("PR images are unhardened debug builds (passwordless root, SSH on). Do not use in production."))
			}

			conn, err := connectToAgent(ctx, SuppressUpdateCheck())
			if err != nil {
				return err
			}
			// Use a closure so the defer always closes the current conn even if
			// it is replaced by the agent pre-update step below.
			defer func() { conn.Close() }()

			// Step 1: Validate that this target is in the WendyOS OTA family before
			// updating the agent as a prerequisite for the OS-image update path.
			versionResp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
			if err != nil {
				return fmt.Errorf("querying device version: %w", err)
			}
			if err := validateOSUpdateIdentity(versionResp); err != nil {
				return err
			}
			// Refuse OTA on a pre-0.17.0 device before touching the agent: its
			// update stack cannot apply the new artifact format, so a reflash is
			// the only path forward. Checked here (before ensureAgentUpToDate and
			// any artifact resolution) so it covers auto, --artifact-url, and
			// local-path updates without wasting an agent update.
			if err := requireReflashableOSVersion(versionResp.GetOsVersion()); err != nil {
				return err
			}
			if len(args) > 0 {
				if err := validateLocalOSArtifactConnection(ctx, conn); err != nil {
					return err
				}
			}

			// Step 2: Ensure the agent is at the latest release before updating the OS.
			conn, err = ensureAgentUpToDate(ctx, conn, versionResp, nightly)
			if err != nil {
				return err
			}
			// Re-query after the potential agent restart.
			versionResp, err = conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
			if err != nil {
				return fmt.Errorf("querying device version after agent update: %w", err)
			}

			if err := validateOSUpdateTarget(versionResp); err != nil {
				return err
			}

			// Step 3: Show current OS version. It is also the baseline for
			// detecting a post-reboot rollback.
			preUpdateOSVersion, preUpdateOSBuild := versionResp.GetOsVersion(), updateBuildOf(versionResp)
			if preUpdateOSVersion != "" {
				fmt.Printf("Current OS version: %s\n", osVersionWithBuild(preUpdateOSVersion, preUpdateOSBuild))
			}

			// Only set when the manifest resolved the target; a local artifact or
			// --artifact-url leaves it empty.
			var targetVersion, targetCommit string
			// What the driver pre-flight checks. A published --artifact-url names a
			// release too; a local artifact or an unpublished URL leaves the version
			// empty and limits the pre-flight.
			driverVersion, driverPR := "", prNumber
			if len(args) == 0 && artifactURL != "" && !noDrivers {
				// Before the URL can be swapped for a locally served copy.
				driverVersion, driverPR = releaseOfArtifact(ctx, versionResp.GetDeviceType(), artifactURL)
			}

			// No artifact provided — auto-detect from the reported device type.
			if len(args) == 0 && artifactURL == "" {
				deviceType := versionResp.GetDeviceType()
				storageMedium := versionResp.GetStorageMedium()
				otaURL, latestVer, commit, autoErr := resolveOTA(prNumber, deviceType, storageMedium, nightly)
				if autoErr != nil {
					// A --pr update must resolve to that PR's build or fail outright —
					// falling back to the interactive (non-PR) device picker below would
					// silently serve a stable/nightly artifact instead of the requested
					// PR build.
					if prNumber > 0 {
						return autoErr
					}
					// Device type is missing or not in the update catalog — fall back to
					// a device picker so the user can force the correct device type.
					// The latest version (or latest nightly with --nightly) is then chosen
					// automatically, consistent with the normal auto-detect path.
					if deviceType == "" {
						fmt.Println("Warning: this device did not report a device type, so the update target cannot be selected automatically.")
					} else {
						fmt.Printf("Warning: device type %q is not recognized in the update catalog.\n", deviceType)
					}
					fmt.Println("Please select the correct device type to continue.")
					fmt.Println()
					otaURL, latestVer, autoErr = pickDeviceTypeAndGetLatestOTA(storageMedium, nightly)
					if autoErr != nil {
						return autoErr
					}
				} else {
					// Not for a device type picked by hand: the pre-flight looks the
					// release up under the type the device reports.
					driverVersion = latestVer
				}
				if osVer := versionResp.GetOsVersion(); osVer != "" && latestVer != "" {
					if osUpdateShouldSkipAlreadyCurrent(prNumber, osVer, preUpdateOSBuild, latestVer, nightly) {
						fmt.Printf("OS is already at the latest version (%s).\n", osVersionWithBuild(osVer, preUpdateOSBuild))
						return nil
					}
					fmt.Printf("Latest OS version: %s\n", latestVer)
				}
				artifactURL, targetVersion, targetCommit = otaURL, latestVer, commit
			}

			// If a local path is provided, resolve and serve it.
			delivery := deviceDownloadsImage
			if len(args) > 0 {
				localPath, err := resolveArtifactPath(args[0])
				if err != nil {
					return err
				}

				// Determine the local IP reachable by the device.
				localIP, err := localIPForHost(ctx, conn.Host)
				if err != nil {
					return fmt.Errorf("determining local IP for device %s: %w", conn.Host, err)
				}

				servedURL, cleanup, err := serveLocalArtifact(localPath, localIP)
				if err != nil {
					return err
				}
				defer cleanup()
				artifactURL = servedURL
				delivery = cliServesImage
				fmt.Printf("Serving artifact at: %s\n", artifactURL)
			} else if artifactURL != "" && shouldServeOSArtifactLocally(ctx, conn, versionResp) {
				// Check the route before downloading a multi-gigabyte image.
				localIP, err := localIPForHost(ctx, conn.Host)
				if err != nil {
					return fmt.Errorf("determining local IP for device %s: %w", conn.Host, err)
				}
				fmt.Println("Device reports no WiFi or routable network address; downloading artifact to serve locally...")
				localPath, err := downloadArtifactToTemp(artifactURL)
				if err != nil {
					return fmt.Errorf("downloading artifact: %w", err)
				}
				defer os.Remove(localPath)

				servedURL, cleanup, err := serveLocalArtifact(localPath, localIP)
				if err != nil {
					return err
				}
				defer cleanup()
				artifactURL = servedURL
				delivery = cliServesImage
				fmt.Printf("Serving artifact at: %s\n", artifactURL)
			}

			if artifactURL == "" {
				return fmt.Errorf("provide a local artifact path or --artifact-url")
			}

			// Refuse a doomed update before anything streams: a .wendy artifact
			// cannot be installed by a device whose image predates the
			// wendyos-update stack.
			if err := osUpdateStackMismatch(versionResp, artifactURL); err != nil {
				return err
			}

			if driversDir != "" {
				if err := checkDriversDir(conn, driversDir); err != nil {
					return err
				}
			}

			// Last point before anything transfers. Staging a rebuild that fails is
			// the case where the device loses a driver it has today, so the operator
			// decides rather than finding out after the reboot.
			pf := warnDriverAddonsBeforeUpdate(ctx, conn, versionResp.GetDeviceType(), driverVersion, driversDir, driverPR, !noDrivers, delivery)
			if !noDrivers && pf.blocking() {
				if err := confirmDriverPreflight(pf, isInteractiveTerminal()); err != nil {
					return err
				}
			}

			baseline := readOSUpdateBaseline(ctx, conn)
			baseline.preVersion = preUpdateOSVersion
			baseline.wantBuild = osBuild{label: installedOSBuild(prNumber, targetVersion), commit: targetCommit}
			recordCleared, err := applyOSUpdate(ctx, conn, artifactURL, noDrivers || pf.blocking())
			baseline.recordCleared = recordCleared
			if err != nil {
				return err
			}

			fmt.Println("WendyOS update applied. Device is rebooting...")
			if err := waitForDeviceOnline(ctx, conn); err != nil {
				return err
			}
			fmt.Println("Device is back online.")
			if err := reportOSUpdateOutcome(ctx, conn, preUpdateOSVersion, baseline); err != nil {
				return err
			}
			if plainStable && replacedByRelease(preUpdateOSVersion, preUpdateOSBuild, targetVersion) {
				takeAgentBackToRelease(ctx, conn)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&artifactURL, "artifact-url", "", "OS update artifact URL (remote)")
	cmd.Flags().BoolVar(&nightly, "nightly", false, "Use the latest nightly (prerelease) build for both agent and OS")
	cmd.Flags().StringVar(&driversDir, "drivers-dir", "",
		"Stage driver add-ons for the target kernel from local .raw files in this directory, instead of the registry (for networks with no internet access)")
	cmd.Flags().BoolVar(&noDrivers, "no-drivers", false,
		"Update even if driver add-ons cannot be staged for the target kernel; skips this command's staging and its confirmation")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "OTA-update to the image built by wendyos-builder PR #N (debug build; mutually exclusive with a positional artifact path and --artifact-url)")

	return cmd
}

// streamOSUpdate starts an UpdateOS stream for artifactURL on conn and reports
// progress: a spinner when interactive, a silent drain otherwise. It does not
// wait for the post-update reboot.
func streamOSUpdate(ctx context.Context, conn *grpcclient.AgentConnection, artifactURL, updaterBackend string, allowDriverLoss bool) error {
	// Cancelling the stream once Completed arrives tells the agent it can reboot.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := conn.AgentService.UpdateOS(ctx, &agentpb.UpdateOSRequest{
		ArtifactUrl:     artifactURL,
		UpdaterBackend:  updaterBackend,
		AllowDriverLoss: allowDriverLoss,
	})
	if err != nil {
		return fmt.Errorf("starting OS update: %w", err)
	}

	if !isInteractiveTerminal() {
		err = drainOSUpdateStream(stream)
	} else {
		err = spinOSUpdateStream(stream)
	}
	if errors.Is(err, errOSUpdateLostAfterInstall) {
		fmt.Fprintln(os.Stderr, tui.WarningMessage("Lost the connection after the update was installed; the device is rebooting to apply it."))
		return nil
	}
	return err
}

var osUpdateProgressProgram = func(model tea.Model) *tea.Program { return tui.NewProgressProgram(model) }

func spinOSUpdateStream(stream agentpb.WendyAgentService_UpdateOSClient) error {
	spin := tui.NewSpinner("Downloading update...")
	p := osUpdateProgressProgram(spin)

	result := make(chan error, 1)
	go func() {
		err := receiveOSUpdate(stream, func(phase string, percent int32) {
			p.Send(tui.SpinnerUpdateMsg{Label: progressLabel(phase, percent)})
		})
		result <- err
		if errors.Is(err, errOSUpdateLostAfterInstall) {
			err = nil
		}
		p.Send(tui.SpinnerDoneMsg{Err: err})
	}()

	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return fmt.Errorf("TUI error: %w", err)
	}
	spinModel, ok := finalModel.(tui.SpinnerModel)
	if !ok {
		return fmt.Errorf("TUI error: unexpected model type %T", finalModel)
	}
	if !spinModel.Done() {
		return ErrUserCancelled
	}
	return <-result
}

// resolveArtifactPath resolves a local file path or directory to an OS update
// artifact. A direct file path is returned as-is (any extension). A directory
// is searched for a .wendy artifact the device can install.
func resolveArtifactPath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving path: %w", err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("artifact not found: %w", err)
	}

	if !info.IsDir() {
		return absPath, nil
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return "", fmt.Errorf("reading directory: %w", err)
	}

	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".wendy") {
			fmt.Printf("Found artifact: %s\n", name)
			return filepath.Join(absPath, name), nil
		}
	}

	return "", fmt.Errorf("no .wendy artifact found in directory: %s", absPath)
}

// artifactSuffix returns the OS-update artifact extension to use when caching
// or serving artifactURL locally: ".wendy", whether or not the URL itself
// carries that extension. wendyos-update keys off the artifact's extension,
// so the extension must survive a local download+serve round-trip — serving
// an artifact under the wrong name makes wendyos-update reject it.
func artifactSuffix(artifactURL string) string {
	return ".wendy"
}

// artifactURLPath generates a short hash prefix for the URL path.
func artifactURLPath(filePath string) string {
	h := sha256.New()
	h.Write([]byte(filePath))
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

// pickListedDeviceFn asks which listed device to use; a seam for tests.
var pickListedDeviceFn = pickFromItems

// pickDeviceTypeAndGetLatestOTA shows a device-type picker and returns the OTA
// artifact URL and manifest key for the latest stable release (or latest nightly when nightly is
// true). No version picker is shown — the version is chosen automatically.
// storageMedium is the device's reported medium, which picks the NVMe variant.
func pickDeviceTypeAndGetLatestOTA(storageMedium string, nightly bool) (string, string, error) {
	installNote(os.Stdout, "Fetching available devices...")

	// The list and the chosen device's update read the same master manifest.
	ctx := withMainManifestMemo(context.Background())
	devices, err := getAvailableDevices(ctx)
	if err != nil {
		return "", "", fmt.Errorf("fetching device manifest: %w", err)
	}

	var items []tui.PickerItem
	names := make(map[string]string, len(devices))
	for _, dev := range devices {
		latestLabel := dev.LatestVersion
		if nightly && dev.NightlyVersion != "" {
			latestLabel = dev.NightlyVersion
		}
		names[dev.Key] = dev.Name
		items = append(items, tui.PickerItem{
			Name:        dev.Name,
			Description: fmt.Sprintf("(latest: %s)", latestLabel),
			Value:       dev.Key,
		})
	}
	if len(items) == 0 {
		return "", "", fmt.Errorf("no devices found in manifest")
	}

	// The rows came from the master manifest alone. Whether the chosen device
	// publishes an update is in its own manifest, read now; when there is no
	// update to use, the list opens again.
	for {
		fmt.Println()
		key, err := pickListedDeviceFn("Select a device type", items)
		if err != nil {
			return "", "", err
		}

		otaURL, latestVer, err := getLatestOTAInfoForDeviceTypeContext(ctx, key, storageMedium, nightly)
		if err != nil {
			fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf("Could not get the update for %s: %v.", names[key], err)))
			fmt.Fprintln(os.Stderr, "Choose it again to retry, or choose another device type.")
			continue
		}
		return otaURL, latestVer, nil
	}
}

// dialOSUpdateAgent retains the target's transport and identity across an OS
// reboot. A Cloud display name is not a LAN address, and a simulator or direct
// connection may use a port other than the default agent port.
func dialOSUpdateAgent(ctx context.Context, prior *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prior == nil {
		return nil, fmt.Errorf("cannot reconnect without the original device")
	}
	if prior.Reconnect != nil {
		return prior.Reconnect(ctx)
	}
	if prior.SimulatorName != "" {
		conn, _, err := connectSimulatorAgent(ctx, prior.SimulatorName, prior.Addr)
		return conn, err
	}
	addr := prior.Addr
	if addr == "" {
		addr = hostPort(prior.Host, defaultAgentPort)
	}
	conn, _, err := connectWithAutoTLSDiagnosticsKeyed(ctx, addr, prior.DevicePinKey)
	return conn, err
}

// pollDeviceOnline blocks until the same device responds to GetAgentVersion or
// the context deadline is reached.
func pollDeviceOnline(ctx context.Context, prior *grpcclient.AgentConnection) error {
	// Give the device a few seconds to begin rebooting before polling.
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for device to come back online: %w", ctx.Err())
	case <-time.After(5 * time.Second):
	}
	for {
		attemptTimeout := 3 * time.Second
		if isCloudConnection(prior) {
			// The pinned Cloud reconnect waits for the relay and agent. Bound
			// each attempt and retry within the OS reboot's ten-minute budget.
			attemptTimeout = 15 * time.Second
		}
		probeCtx, probeCancel := context.WithTimeout(ctx, attemptTimeout)
		conn, err := dialOSUpdateAgent(probeCtx, prior)
		probeCancel()
		if errors.Is(err, errDeviceIdentityRefused) {
			return err
		}
		if err == nil {
			probeCtx2, probeCancel2 := context.WithTimeout(ctx, 3*time.Second)
			_, probeErr := conn.AgentService.GetAgentVersion(probeCtx2, &agentpb.GetAgentVersionRequest{})
			probeCancel2()
			conn.Close()
			if probeErr == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for device to come back online: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

// waitForDeviceOnline polls the device until it responds to GetAgentVersion,
// or until a 10-minute timeout expires. Shows a spinner when running
// interactively; polls silently otherwise. The budget must cover the rollback
// path: two reboots plus the post-update healthcheck timeouts.
func waitForDeviceOnline(ctx context.Context, prior *grpcclient.AgentConnection) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if !isInteractiveTerminal() {
		return pollDeviceOnline(ctx, prior)
	}

	spin := tui.NewSpinner("Waiting for device to come back online...")
	p := tui.NewProgressProgram(spin)
	go func() {
		if err := pollDeviceOnline(ctx, prior); err != nil {
			p.Send(tui.SpinnerDoneMsg{Err: err})
		} else {
			p.Send(tui.SpinnerDoneMsg{})
		}
	}()
	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return fmt.Errorf("TUI error: %w", err)
	}
	_, spinErr := finalModel.(tui.SpinnerModel).Result()
	return spinErr
}

// osUpdateResultMaxAge guards against mistaking a record left over from a
// previous update attempt for the one that just completed.
const osUpdateResultMaxAge = 30 * time.Minute

// applyOSUpdate streams the update to conn's agent. recordCleared reports
// whether that agent drops its old status record once the update installs,
// which every agent with the status RPC does; it is asked before the reboot.
func applyOSUpdate(ctx context.Context, conn *grpcclient.AgentConnection, artifactURL string, allowDriverLoss bool) (recordCleared bool, err error) {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, probeErr := conn.AgentService.GetOSUpdateStatus(probeCtx, &agentpb.GetOSUpdateStatusRequest{})
	cancel()
	// A transport failure cannot establish support for clearing old receipts.
	// Without a successful probe, require independent freshness/slot evidence.
	recordCleared = probeErr == nil
	return recordCleared, streamOSUpdate(ctx, conn, artifactURL, "", allowDriverLoss)
}

// A prior committed update can have the same version and still be within the
// freshness window. Snapshot its result timestamp and booted slot before the
// new transfer so that record cannot be mistaken for this update's verdict.
type osUpdateBaseline struct {
	recordCleared bool
	preVersion    string
	resultAtUnix  int64
	bootedSlot    string
	// The expected image label and optional Builder commit. Empty
	// when none is known or `device update` checks it after a --binary re-apply.
	wantBuild osBuild
}

// The agent's engine probe can take ten seconds. Leave room for the RPC
// overhead, and keep this budget separate from connection and version probes.
const osUpdateStatusTimeout = 15 * time.Second

func readOSUpdateStatus(ctx context.Context, conn *grpcclient.AgentConnection) (*agentpb.GetOSUpdateStatusResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, osUpdateStatusTimeout)
	defer cancel()
	return conn.AgentService.GetOSUpdateStatus(callCtx, &agentpb.GetOSUpdateStatusRequest{IncludeEngineStatus: true})
}

func readOSUpdateBaseline(ctx context.Context, conn *grpcclient.AgentConnection) osUpdateBaseline {
	resp, err := readOSUpdateStatus(ctx, conn)
	if err != nil {
		return osUpdateBaseline{}
	}
	baseline := osUpdateBaseline{bootedSlot: resp.GetEngineStatus().GetCurrentSlot()}
	if resp.GetHasResult() {
		baseline.resultAtUnix = resp.GetCreatedAtUnix()
	}
	return baseline
}

// reportOSUpdateOutcome queries the freshly booted device for the outcome of
// the update (healthcheck verdict, rollback details) and prints it. It
// returns a non-nil error when the update failed or a same-version result
// cannot be verified. Reconnection retains the original authenticated target.
func reportOSUpdateOutcome(ctx context.Context, prior *grpcclient.AgentConnection, preUpdateOSVersion string, baseline osUpdateBaseline) error {
	var resp *agentpb.GetOSUpdateStatusResponse
	var rpcErr error
	var postUpdateOSVersion string
	var postUpdateOSBuild osBuild
	var buildRead bool

	// The agent can answer GetAgentVersion before its boot health gate has
	// committed and written the update result. Wait for that result, not just
	// for a successful status RPC: same-version images cannot be distinguished
	// from a rollback by comparing their version strings.
	// The delegated wendyos-update commit can take up to 60 seconds.
	deadline := time.Now().Add(75 * time.Second)
	for {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := dialOSUpdateAgent(callCtx, prior)
		cancel()
		postUpdateOSVersion, postUpdateOSBuild, buildRead = "", osBuild{}, false
		if err == nil {
			resp, rpcErr = readOSUpdateStatus(ctx, conn)
			versionCtx, versionCancel := context.WithTimeout(ctx, 5*time.Second)
			if ver, verErr := conn.AgentService.GetAgentVersion(versionCtx, &agentpb.GetAgentVersionRequest{}); verErr == nil {
				postUpdateOSVersion, postUpdateOSBuild, buildRead = ver.GetOsVersion(), updateBuildOf(ver), true
			}
			versionCancel()
			conn.Close()
		} else {
			rpcErr = err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(rpcErr, errDeviceIdentityRefused) {
			return rpcErr
		}

		// Unimplemented is definitive (older agent). A missing or stale result
		// can become a committed/rolled-back record as the boot gate finishes.
		if !retryOSUpdateOutcome(resp, rpcErr, time.Now(), baseline) ||
			verifiedSameVersionSlotSwitch(resp, rpcErr, preUpdateOSVersion, postUpdateOSVersion, baseline) ||
			time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	msg, outcomeErr := evaluateOSUpdateOutcomeSince(resp, rpcErr, preUpdateOSVersion, postUpdateOSVersion, postUpdateOSBuild, baseline, time.Now())
	fmt.Println(msg)
	// A failed update has already said what the device fell back to.
	if outcomeErr == nil && !buildRead {
		// The version read failed; ask again rather than report no build.
		outcomeErr = reportRunningOSBuild(ctx, prior, baseline.wantBuild)
	} else if outcomeErr == nil {
		var note string
		if note, outcomeErr = checkRequestedOSBuild(baseline.wantBuild, postUpdateOSBuild); note != "" {
			fmt.Println(note)
		}
	}
	reportDriverAddonsAfterUpdate(ctx, prior)
	return outcomeErr
}

func retryOSUpdateOutcome(resp *agentpb.GetOSUpdateStatusResponse, rpcErr error, now time.Time, baseline osUpdateBaseline) bool {
	if status.Code(rpcErr) == codes.Unimplemented {
		return false
	}
	return rpcErr != nil || !usableOSUpdateOutcomeSince(resp, now, baseline)
}

func usableOSUpdateOutcomeSince(resp *agentpb.GetOSUpdateStatusResponse, now time.Time, baseline osUpdateBaseline) bool {
	// Agents that clear the previous receipt can report a fresh result even
	// when the device clock is behind the CLI or moved backwards during boot.
	clearedResult := baseline.recordCleared && baseline.preVersion != "" &&
		resp.GetOldOsVersion() == baseline.preVersion && resp.GetHasResult() &&
		resp.GetOutcome() != agentpb.GetOSUpdateStatusResponse_OUTCOME_UNSPECIFIED
	if (!usableOSUpdateOutcome(resp, now) && !clearedResult) ||
		(baseline.resultAtUnix != 0 && (resp.GetCreatedAtUnix() == baseline.resultAtUnix ||
			(!clearedResult && resp.GetCreatedAtUnix() < baseline.resultAtUnix))) {
		return false
	}
	// A/B OTA installs the inactive slot. A still-booted old slot alongside a
	// committed record is contradictory, even when both images share a version.
	if resp.GetOutcome() == agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED &&
		baseline.bootedSlot != "" && resp.GetEngineStatus().GetCurrentSlot() != "" &&
		resp.GetEngineStatus().GetCurrentSlot() == baseline.bootedSlot {
		return false
	}
	return true
}

// A successful A/B install writes the inactive slot, then boots and commits
// it. Some fielded devices retain an old agent result record even after the
// updater has committed the new slot. For a same-version image, a changed,
// booted updater slot with no pending work is sufficient independent evidence
// that this install succeeded. The U-Boot connector does not report rootfs
// health, so also require its bootloader to have disarmed the trial and pinned
// the running slot. The updater can clear pending state after MarkGood fails.
// Require an unambiguous A/B snapshot;
// a changed version alone follows the existing fallback below.
func verifiedSameVersionSlotSwitch(resp *agentpb.GetOSUpdateStatusResponse, rpcErr error, preVersion, postVersion string, baseline osUpdateBaseline) bool {
	if rpcErr != nil || preVersion == "" || preVersion != postVersion ||
		(baseline.bootedSlot != "A" && baseline.bootedSlot != "B") {
		return false
	}
	engine := resp.GetEngineStatus()
	if engine == nil || engine.GetPending() != nil || engine.GetCurrentSlot() == "" ||
		engine.GetCurrentSlot() == baseline.bootedSlot {
		return false
	}
	if engine.GetConnector() == "ubootenv" && !verifiedUBootCommit(engine) {
		return false
	}
	want := "A"
	if baseline.bootedSlot == "A" {
		want = "B"
	}
	if engine.GetCurrentSlot() != want {
		return false
	}
	if len(engine.GetSlots()) != 2 {
		return false
	}
	bootedCount := 0
	targetHealthy := false
	seen := make(map[string]bool, 2)
	for _, slot := range engine.GetSlots() {
		name := slot.GetSlot()
		if (name != "A" && name != "B") || seen[name] {
			return false
		}
		seen[name] = true
		if slot.GetBooted() {
			bootedCount++
		}
		if slot.GetSlot() == want && slot.GetBooted() &&
			(slot.GetRootfsHealth() == "normal" ||
				(engine.GetConnector() == "ubootenv" && slot.GetRootfsHealth() == "")) {
			targetHealthy = true
		}
	}
	return seen["A"] && seen["B"] && bootedCount == 1 && targetHealthy
}

// U-Boot has no per-slot rootfs health field. Its environment must confirm
// both that the trial is disarmed and that the next boot selects this slot.
// Missing or unknown diagnostics cannot establish a committed boot.
func verifiedUBootCommit(engine *agentpb.OSUpdateEngineStatus) bool {
	var bootSlot string
	switch engine.GetCurrentSlot() {
	case "A":
		bootSlot = "0"
	case "B":
		bootSlot = "1"
	default:
		return false
	}
	diagnostics := engine.GetDiagnostics()
	return diagnostics["wendyos_upgrade_available"] == "0" && diagnostics["wendyos_boot_slot"] == bootSlot
}

func evaluateOSUpdateOutcomeSince(resp *agentpb.GetOSUpdateStatusResponse, rpcErr error,
	preVersion, postVersion string, postBuild osBuild, baseline osUpdateBaseline, now time.Time) (string, error) {
	// A fresh terminal result, including rollback and commit failure, always
	// takes precedence over a slot snapshot.
	if rpcErr == nil && usableOSUpdateOutcomeSince(resp, now, baseline) {
		return evaluateOSUpdateOutcome(resp, nil, preVersion, postVersion, postBuild, baseline.recordCleared, now)
	}
	if verifiedSameVersionSlotSwitch(resp, rpcErr, preVersion, postVersion, baseline) {
		return fmt.Sprintf("Update verified by A/B slot switch: slot %s is booted with no pending update; device is running %s.",
			resp.GetEngineStatus().GetCurrentSlot(), osVersionWithBuild(postVersion, postBuild)), nil
	}
	// The previous attempt's record cannot prove this update. Preserve the
	// existing version-only fallback, which fails closed for same-version OSes.
	return evaluateOSUpdateOutcome(nil, rpcErr, preVersion, postVersion, postBuild, false, now)
}

func usableOSUpdateOutcome(resp *agentpb.GetOSUpdateStatusResponse, now time.Time) bool {
	return resp.GetHasResult() &&
		resp.GetOutcome() != agentpb.GetOSUpdateStatusResponse_OUTCOME_UNSPECIFIED &&
		now.Sub(time.Unix(resp.GetCreatedAtUnix(), 0)) <= osUpdateResultMaxAge
}

// evaluateOSUpdateOutcome turns the device's update-status report (or the
// failure to obtain one) into a user-facing message and an error when the
// update failed or a same-version result cannot be verified. postUpdateOSBuild
// is only named beside the running version; the verdict rests on the versions
// and the record. Pure function, unit-tested.
func evaluateOSUpdateOutcome(
	resp *agentpb.GetOSUpdateStatusResponse,
	rpcErr error,
	preUpdateOSVersion, postUpdateOSVersion string,
	postUpdateOSBuild osBuild,
	recordCleared bool,
	now time.Time,
) (string, error) {
	// Record age uses the device clock, which an offline device cannot sync, so
	// a cleared record is trusted instead when it starts from this update's
	// version; one an earlier update left behind starts elsewhere.
	thisUpdate := recordCleared && preUpdateOSVersion != "" && resp.GetOldOsVersion() == preUpdateOSVersion
	usable := rpcErr == nil && resp.GetHasResult() &&
		resp.GetOutcome() != agentpb.GetOSUpdateStatusResponse_OUTCOME_UNSPECIFIED &&
		(thisUpdate || now.Sub(time.Unix(resp.GetCreatedAtUnix(), 0)) <= osUpdateResultMaxAge)

	if !usable {
		// The device cannot report healthcheck results for this update — the
		// new OS image may bundle an agent without healthcheck support, which
		// commits without verification. Fall back to comparing OS versions.
		switch {
		case postUpdateOSVersion == "":
			return "The update outcome could not be verified; check the device with `wendy status`.",
				errors.New("OS update outcome unverified; no usable result or running OS version is available")
		case postUpdateOSVersion == preUpdateOSVersion:
			return fmt.Sprintf("The device is running %s, but the update outcome could not be verified. "+
				"Images can share an OS version; check `wendy os update-status` for the committed slot or rollback details.",
				osVersionWithBuild(postUpdateOSVersion, postUpdateOSBuild)), errors.New("OS update outcome unverified; unchanged version cannot distinguish commit from rollback")
		default:
			healthDetail := "A fresh post-update health result was not available; check `wendy os update-status` for the committed slot and health details."
			if status.Code(rpcErr) == codes.Unimplemented {
				healthDetail = "Post-update health verification is not supported by this device's agent."
			}
			return fmt.Sprintf("Update applied; device is now running %s. "+
				"(%s)", osVersionWithBuild(postUpdateOSVersion, postUpdateOSBuild), healthDetail), nil
		}
	}

	switch resp.GetOutcome() {
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED:
		// When the agent also reports a live updater snapshot, require its
		// current slot to be booted and free of pending work before claiming
		// success. Older agents without this snapshot still use the committed
		// health record as the authoritative result.
		if engine := resp.GetEngineStatus(); engine != nil {
			if engine.GetPending() != nil {
				return "Warning: the health gate recorded a commit but the updater still reports a pending update.",
					errors.New("OS update status still has a pending update")
			}
			if engine.GetConnector() == "ubootenv" && !verifiedUBootCommit(engine) {
				return "The health gate recorded a commit, but U-Boot confirmation of the running slot could not be verified; check `wendy os update-status`.",
					errors.New("OS update outcome unverified; U-Boot slot confirmation is missing or contradictory")
			}
			for _, slot := range engine.GetSlots() {
				if slot.GetSlot() == engine.GetCurrentSlot() && engine.GetCurrentSlot() != "" &&
					(!slot.GetBooted() || (slot.GetRootfsHealth() != "" && slot.GetRootfsHealth() != "normal")) {
					return "Warning: the committed update's current slot is not healthy and booted.",
						errors.New("OS update committed but current slot is not healthy")
				}
			}
		}
		// Both versions come from wendyOSVersion() on the device, so they are
		// directly comparable. A mismatch means the record describes a commit
		// to an OS the device is not running — most likely a record from an
		// earlier attempt, or an update that did not survive the reboot.
		if postUpdateOSVersion != "" && resp.GetNewOsVersion() != "" && postUpdateOSVersion != resp.GetNewOsVersion() {
			return fmt.Sprintf("Warning: the device reports a committed update to %s but is running %s — "+
					"the status may belong to an earlier update. Check the device with `wendy status`.",
					resp.GetNewOsVersion(), osVersionWithBuild(postUpdateOSVersion, postUpdateOSBuild)),
				errors.New("OS update status does not match the running OS version")
		}
		runningVersion := postUpdateOSVersion
		if runningVersion == "" {
			runningVersion = resp.GetNewOsVersion()
		}
		return fmt.Sprintf("Update verified: critical services healthy. Device is running %s.", osVersionWithBuild(runningVersion, postUpdateOSBuild)), nil

	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK:
		var b strings.Builder
		rolledBackTo := resp.GetOldOsVersion()
		if rolledBackTo == "" {
			rolledBackTo = postUpdateOSVersion
		}
		reason := classifyOSRollback(resp.GetServices(), resp.GetNote())
		switch reason {
		case rollbackReasonNotBooted:
			fmt.Fprintf(&b, "The new OS did not boot; the device fell back to %s and the update was rolled back.\n", rolledBackTo)
		case rollbackReasonHealthchecks:
			fmt.Fprintf(&b, "Update failed post-reboot healthchecks and was rolled back to %s.\n", rolledBackTo)
		default:
			fmt.Fprintf(&b, "Update was rolled back to %s.\n", rolledBackTo)
		}
		writeFailedServices(&b, resp.GetServices())
		// When the updater ran its own health gate (wendyos-update health.d),
		// there are no per-service results — the reason is carried in the note.
		if note := resp.GetNote(); note != "" {
			fmt.Fprintf(&b, "Reason: %s\n", note)
		}
		if re := resp.GetRollbackError(); re != "" {
			fmt.Fprintf(&b, "Rollback error: %s\n", re)
		}
		return strings.TrimRight(b.String(), "\n"), rolledBackError(reason)

	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLBACK_FAILED:
		var b strings.Builder
		reason := classifyOSRollback(resp.GetServices(), resp.GetNote())
		switch reason {
		case rollbackReasonNotBooted:
			b.WriteString("The new OS did not boot, and the automatic rollback could not be performed. " +
				"The device may be in a degraded state.\n")
		case rollbackReasonHealthchecks:
			b.WriteString("Update failed post-reboot healthchecks, and the automatic rollback could not be performed. " +
				"The device may be in a degraded state.\n")
		default:
			b.WriteString("The update did not stick, and the automatic rollback could not be performed. " +
				"The device may be in a degraded state.\n")
		}
		writeFailedServices(&b, resp.GetServices())
		// When the updater ran its own health gate (wendyos-update health.d),
		// there are no per-service results — the reason is carried in the note.
		if note := resp.GetNote(); note != "" {
			fmt.Fprintf(&b, "Reason: %s\n", note)
		}
		if re := resp.GetRollbackError(); re != "" {
			fmt.Fprintf(&b, "Rollback error: %s\n", re)
		}
		return strings.TrimRight(b.String(), "\n"), rollbackFailedError(reason)

	default: // OUTCOME_COMMIT_FAILED
		msg := "The update could not be committed: no health verdict was rendered. " +
			"The device retries the commit on its next agent restart; if it is never committed, the OS reverts on the next reboot."
		if note := resp.GetNote(); note != "" {
			msg += "\nReason: " + note
		}
		return msg, errors.New("OS update commit failed")
	}
}

// newOSUpdateStatusCmd reports the device's record of its most recent OS update
// without performing one. It is the only way to read why a commit failed when
// the device has no shell access: the gate persists the reason and re-records
// it on each agent restart while the commit keeps failing.
func newOSUpdateStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update-status",
		Short: "Show the result of the most recent WendyOS update",
		Long: `Report the device's record of its most recent OS update attempt
(committed, rolled back, or commit-failed), including the captured failure
reason. Useful for diagnosing an update without shell access to the device.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			conn, err := connectToAgent(ctx, SuppressUpdateCheck())
			if err != nil {
				return err
			}
			defer conn.Close()

			// Ask for the live wendyos-update engine snapshot too. The persisted
			// record is written by the agent's boot-time gate and can be absent
			// (e.g. a delegated-health commit that never wrote one), but the
			// engine status is authoritative on every wendyos-update device and
			// is what lets a nightly commit be told apart from a rollback without
			// shell access — nightlies keep the same WendyOS-x.y.z version string.
			resp, err := conn.AgentService.GetOSUpdateStatus(ctx, &agentpb.GetOSUpdateStatusRequest{IncludeEngineStatus: true})
			if err != nil {
				return osUpdateStatusError(ctx, conn.AgentService, err)
			}
			if jsonOutput {
				out, mErr := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(resp)
				if mErr != nil {
					return fmt.Errorf("encoding OS update status as JSON: %w", mErr)
				}
				fmt.Println(string(out))
				return nil
			}
			fmt.Println(formatOSUpdateStatus(resp))
			if es := resp.GetEngineStatus(); es != nil {
				fmt.Println()
				fmt.Print(formatEngineStatus(es))
			}
			return nil
		},
	}
}

// osUpdateStatusError maps a GetOSUpdateStatus failure to what the user is
// told. An Unimplemented RPC means the connected agent predates the
// GetOSUpdateStatus RPC — except on a Mac agent, where OS update status is
// permanently unsupported (there is no WendyOS OTA on macOS at all), so
// telling the user to "update the agent first" would be misleading: no future
// agent update will make this RPC available there. macOSBetaUnsupportedFeatureError
// re-probes GetAgentVersion to tell the two cases apart.
func osUpdateStatusError(ctx context.Context, agent agentpb.WendyAgentServiceClient, err error) error {
	if status.Code(err) == codes.Unimplemented {
		if macErr := macOSBetaUnsupportedFeatureError(ctx, agent, err, "OS update status"); macErr != nil {
			return macErr
		}
		return fmt.Errorf("this device's agent does not report OS update status; update the agent first")
	}
	return fmt.Errorf("querying OS update status: %w", err)
}

// formatOSUpdateStatus renders a persisted OS-update record as-is, with no
// staleness or version inference (unlike evaluateOSUpdateOutcome, which judges
// a just-completed update). This keeps a past commit failure diagnosable after
// the fact.
func formatOSUpdateStatus(resp *agentpb.GetOSUpdateStatusResponse) string {
	if resp == nil || !resp.GetHasResult() {
		return "No OS update has been recorded on this device."
	}

	var b strings.Builder
	switch resp.GetOutcome() {
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED:
		b.WriteString("Last OS update: committed (healthchecks passed).\n")
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK:
		switch classifyOSRollback(resp.GetServices(), resp.GetNote()) {
		case rollbackReasonNotBooted:
			b.WriteString("Last OS update: rolled back — the new OS did not boot.\n")
		case rollbackReasonHealthchecks:
			b.WriteString("Last OS update: rolled back after failed healthchecks.\n")
		default:
			b.WriteString("Last OS update: rolled back.\n")
		}
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLBACK_FAILED:
		switch classifyOSRollback(resp.GetServices(), resp.GetNote()) {
		case rollbackReasonNotBooted:
			b.WriteString("Last OS update: the new OS did not boot and the rollback could not be performed.\n")
		case rollbackReasonHealthchecks:
			b.WriteString("Last OS update: healthchecks failed and the rollback could not be performed.\n")
		default:
			b.WriteString("Last OS update: the update did not stick and the rollback could not be performed.\n")
		}
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMIT_FAILED:
		b.WriteString("Last OS update: the commit did not complete (no health verdict was rendered); it will be retried.\n")
	default:
		b.WriteString("Last OS update: outcome unknown.\n")
	}

	if v := resp.GetOldOsVersion(); v != "" {
		fmt.Fprintf(&b, "  Previous version: %s\n", v)
	}
	if v := resp.GetNewOsVersion(); v != "" {
		fmt.Fprintf(&b, "  Update version:   %s\n", v)
	}
	writeFailedServices(&b, resp.GetServices())
	if note := resp.GetNote(); note != "" {
		fmt.Fprintf(&b, "Reason: %s\n", note)
	}
	if re := resp.GetRollbackError(); re != "" {
		fmt.Fprintf(&b, "Rollback error: %s\n", re)
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatEngineStatus renders the live wendyos-update engine snapshot: the
// booted slot and its health, and any pending (un-committed) update. This is
// the ground truth for "did the update stick?" on a device with no shell
// access, and unlike the OS version string it distinguishes a committed
// nightly from a rolled-back one.
func formatEngineStatus(es *agentpb.OSUpdateEngineStatus) string {
	var b strings.Builder
	b.WriteString("Engine status (wendyos-update):\n")
	if c := es.GetConnector(); c != "" {
		fmt.Fprintf(&b, "  Connector:    %s\n", c)
	}
	if cs := es.GetCurrentSlot(); cs != "" {
		fmt.Fprintf(&b, "  Booted slot:  %s\n", cs)
	}
	for _, s := range es.GetSlots() {
		marker := " "
		if s.GetBooted() {
			marker = "*"
		}
		fmt.Fprintf(&b, "  %s slot %s", marker, s.GetSlot())
		if h := s.GetRootfsHealth(); h != "" {
			fmt.Fprintf(&b, " health=%s", h)
		}
		if d := s.GetDistro(); d != "" {
			fmt.Fprintf(&b, " distro=%s", d)
		}
		if bl := s.GetBuildId(); bl != "" {
			fmt.Fprintf(&b, " build=%s", bl)
		}
		if r := s.GetRetries(); r != "" {
			fmt.Fprintf(&b, " retries=%s", r)
		}
		if n := s.GetNote(); n != "" {
			fmt.Fprintf(&b, " note=%q", n)
		}
		b.WriteString("\n")
	}
	if p := es.GetPending(); p != nil {
		fmt.Fprintf(&b, "  Pending update: %s", p.GetArtifactName())
		if v := p.GetArtifactVersion(); v != "" {
			fmt.Fprintf(&b, " (%s)", v)
		}
		if ph := p.GetPhase(); ph != "" {
			fmt.Fprintf(&b, " phase=%s", ph)
		}
		if ts := p.GetTargetSlot(); ts != "" {
			fmt.Fprintf(&b, " target_slot=%s", ts)
		}
		b.WriteString("\n")
	}
	if d := es.GetDiagnostics(); len(d) > 0 {
		b.WriteString("  Diagnostics (raw):\n")
		for _, k := range sortedKeys(d) {
			fmt.Fprintf(&b, "    %s = %s\n", k, d[k])
		}
	}
	return b.String()
}

// sortedKeys returns a map's keys in lexical order so diagnostic output is
// stable across calls (Go map iteration order is randomized).
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// osRollbackReason classifies why an OS update was rolled back. The CLI used to
// state "critical services failed healthchecks" for every rollback, which is
// false whenever the update backend runs its own health gate: wendyos-update's
// boot verifier marks a deployment failed *before* commit when the new slot
// never booted, so /etc/wendyos-update/health.d never runs at all. Reporting a
// healthcheck failure then points the reader at the wrong layer entirely
// (WDY-2200).
type osRollbackReason int

const (
	// rollbackReasonUnknown: the record does not say why. The CLI reports the
	// rollback and the captured reason without naming a cause of its own.
	rollbackReasonUnknown osRollbackReason = iota
	// rollbackReasonHealthchecks: a critical service failed, so the agent's own
	// CheckAll rejected the update. This is a genuine healthcheck failure.
	rollbackReasonHealthchecks
	// rollbackReasonNotBooted: the new OS never produced a healthy boot — the
	// firmware fell back to the old slot, or the deployment was already marked
	// failed — so no healthcheck was ever reached.
	rollbackReasonNotBooted
)

// updaterNeverBootedMarkers are substrings of a wendyos-update commit rejection
// that mean the new slot never booted. They are matched on the note because the
// exit code cannot distinguish these cases: the CLI contract's exit 4 covers
// both platform-verification and health.d failures, while an already-marked-
// failed deployment exits 1. An unmatched note yields rollbackReasonUnknown,
// which asserts nothing — the property that matters is that the CLI never claims
// a healthcheck failure it cannot substantiate.
//
// A structured reason field on the agent's status response would remove this
// matching entirely; until then, matching the note keeps every already-deployed
// agent honest, because they all report it.
var updaterNeverBootedMarkers = []string{
	"is marked failed",  // engine.Commit: pending update <x> is marked failed
	"firmware fallback", // engine.Commit / VerifyBoot: booted slot != target slot
	"never swapped",     // engine.Commit: written but never swapped
}

// updaterHealthcheckMarker matches engine.HookError for the gating health phase,
// which formats as `health hook "<name>" failed: <err>`. The delegated path
// reports no per-service results, so without this a genuine
// /etc/wendyos-update/health.d rejection would fall through to
// rollbackReasonUnknown and discard the one thing the record does establish.
const updaterHealthcheckMarker = "health hook"

// classifyOSRollback determines why an update was rolled back. A failed service
// is decisive: only the agent-run CheckAll path populates service results, and
// it records only failures it actually observed. The never-booted markers are
// checked before the health marker because the boot verifier marks a deployment
// failed before commit ever reaches health.d, so a record carrying both is a
// never-booted one.
func classifyOSRollback(services []*agentpb.GetOSUpdateStatusResponse_ServiceResult, note string) osRollbackReason {
	for _, svc := range services {
		if svc.GetStatus() == agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED {
			return rollbackReasonHealthchecks
		}
	}
	lowered := strings.ToLower(note)
	for _, marker := range updaterNeverBootedMarkers {
		if strings.Contains(lowered, marker) {
			return rollbackReasonNotBooted
		}
	}
	if strings.Contains(lowered, updaterHealthcheckMarker) {
		return rollbackReasonHealthchecks
	}
	return rollbackReasonUnknown
}

// rolledBackError is the exit error for a rolled-back update, worded to match
// what the record actually supports.
func rolledBackError(reason osRollbackReason) error {
	switch reason {
	case rollbackReasonNotBooted:
		return errors.New("OS update rolled back: the new OS did not boot")
	case rollbackReasonHealthchecks:
		return errors.New("OS update rolled back: critical services failed healthchecks")
	default:
		return errors.New("OS update rolled back")
	}
}

// rollbackFailedError is the exit error for an update that failed and could not
// be rolled back.
func rollbackFailedError(reason osRollbackReason) error {
	switch reason {
	case rollbackReasonNotBooted:
		return errors.New("the new OS did not boot and automatic rollback did not run")
	case rollbackReasonHealthchecks:
		return errors.New("OS update healthchecks failed and automatic rollback did not run")
	default:
		return errors.New("OS update did not stick and automatic rollback did not run")
	}
}

func writeFailedServices(b *strings.Builder, services []*agentpb.GetOSUpdateStatusResponse_ServiceResult) {
	header := false
	for _, svc := range services {
		if svc.GetStatus() != agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED {
			continue
		}
		if !header {
			b.WriteString("Failed services:\n")
			header = true
		}
		fmt.Fprintf(b, "  - %s: %s\n", svc.GetUnit(), svc.GetReason())
	}
}

func localIPForHost(ctx context.Context, host string) (string, error) {
	// Strip port if present.
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	// dialHost is what we pass to net.Dial (may include an IPv6 zone).
	dialHost := host

	// Detect whether the host is already an IP literal. For IPv6 link-local
	// addresses the zone identifier (e.g. "%en0") must be stripped before
	// calling net.ParseIP, but preserved for dialing.
	var parsedIP net.IP
	if i := strings.Index(host, "%"); i != -1 {
		parsedIP = net.ParseIP(host[:i])
	} else {
		parsedIP = net.ParseIP(host)
	}

	if parsedIP == nil {
		// Not an IP literal — resolve via DNS, falling back to an mDNS browse
		// for ".local" names. The shipped CGO_ENABLED=0 binary can't resolve
		// ".local" via the OS resolver, so without this fallback `wendy os`
		// commands targeting a ".local" host fail on Linux/Windows (issue #1155).
		ip := resolveHostMDNSFallback(ctx, host)
		if ip == "" {
			return "", fmt.Errorf("resolving %s: no addresses found%s", host, mdnsLocalHint(host))
		}
		// An mDNS-discovered IPv6 link-local address carries a zone (e.g.
		// fe80::1%en0): keep it for dialing but strip it before ParseIP.
		dialHost = ip
		ipForParse := ip
		if i := strings.Index(ip, "%"); i != -1 {
			ipForParse = ip[:i]
		}
		parsedIP = net.ParseIP(ipForParse)
		if parsedIP == nil {
			return "", fmt.Errorf("resolving %s: invalid address %q", host, ip)
		}
	}

	// The routing table may send a link-local address out another device's
	// link; an enrolled agent serves only its mTLS port.
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ip, ok := linkLocalSourceIPFn(probeCtx, dialHost, defaultAgentPort, defaultAgentPort+agentMTLSPortOffset)
	cancel()
	if ok {
		return ip, nil
	}

	network := "udp4"
	if parsedIP.To4() == nil {
		network = "udp6"
	}
	dialAddr := net.JoinHostPort(dialHost, fmt.Sprintf("%d", defaultAgentPort))

	// Use UDP dial to determine which local IP would be used to reach the target.
	// No actual packets are sent — this just queries the routing table.
	conn, err := net.Dial(network, dialAddr)
	if err != nil {
		return "", fmt.Errorf("determining route to %s: %w", dialHost, err)
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)
	if localAddr.Zone != "" {
		return localAddr.IP.String() + "%" + localAddr.Zone, nil
	}
	return localAddr.IP.String(), nil
}

// ipForURL converts a local IP (possibly "fe80::1%en0") to the host component
// for an HTTP URL. IPv6 zone IDs are percent-encoded per RFC 6874 so the raw
// '%' does not produce an invalid URL.
func ipForURL(ip string) string {
	if i := strings.Index(ip, "%"); i != -1 {
		return ip[:i] + "%25" + ip[i+1:]
	}
	return ip
}

// drainOSUpdateStream reads all messages from an UpdateOS stream without a
// TUI, printing phase label changes to stderr. Used when stdout is not a TTY.
func drainOSUpdateStream(stream agentpb.WendyAgentService_UpdateOSClient) error {
	var lastPhase string
	lastDecile := int32(-1)
	return receiveOSUpdate(stream, func(phase string, percent int32) {
		// Print on every phase change, and at each 10% step within a phase,
		// so non-interactive logs show steady progress without flooding.
		decile := percent / 10
		if phase != lastPhase || (percent > 0 && decile != lastDecile) {
			fmt.Fprintln(os.Stderr, progressLabel(phase, percent))
			lastPhase = phase
			lastDecile = decile
		}
	})
}

// errOSUpdateLostAfterInstall reports a stream that broke after the device said
// the install was done: the update is staged and the device is rebooting.
var errOSUpdateLostAfterInstall = errors.New("OS update stream lost after the install finished")

// receiveOSUpdate reads an UpdateOS stream until Completed or Failed, passing
// each progress frame to onProgress.
func receiveOSUpdate(stream agentpb.WendyAgentService_UpdateOSClient, onProgress func(phase string, percent int32)) error {
	installed := false
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return fmt.Errorf("OS update stream ended without completion: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			// Agents that reboot straight after the last frames can lose them.
			if installed && status.Code(err) == codes.Unavailable {
				return fmt.Errorf("%w: %w", errOSUpdateLostAfterInstall, err)
			}
			return err
		}
		if progress := resp.GetProgress(); progress != nil {
			onProgress(progress.GetPhase(), progress.GetPercent())
			// wendyos-update reports done only after a successful install.
			if phase := progress.GetPhase(); phase == "done" || phase == "finalizing" {
				installed = true
			}
		}
		if resp.GetCompleted() != nil {
			return nil
		}
		if failed := resp.GetFailed(); failed != nil {
			return fmt.Errorf("update failed: %s", failed.GetErrorMessage())
		}
	}
}

// phaseLabel converts an update-progress phase string to a user-friendly
// spinner label.
func phaseLabel(phase string) string {
	switch phase {
	case "downloading":
		return "Downloading update..."
	case "installing":
		return "Installing update..."
	case "finalizing":
		return "Finalizing..."
	default:
		if phase != "" {
			return strings.ToUpper(phase[:1]) + phase[1:] + "..."
		}
		return "Updating WendyOS..."
	}
}

// progressLabel renders a phase plus its percentage when the agent reports one,
// e.g. "Installing update (42%)". A percent of 0 is treated as "unknown" and
// the bare phase label is shown. This surfaces real progress during the long
// download/install so the operation doesn't look hung.
func progressLabel(phase string, percent int32) string {
	label := phaseLabel(phase)
	if percent > 0 {
		return strings.TrimSuffix(label, "...") + fmt.Sprintf(" (%d%%)", percent)
	}
	return label
}

// ensureAgentUpToDate checks the agent version on the device against the latest
// available version, resolved GCS-first with a GitHub releases fallback (see
// resolveAgentVersion). If the device is behind, it downloads the latest binary,
// uploads it (causing the agent to restart), waits for it to come back, and
// returns a fresh connection. If the agent is already current or the check fails
// non-fatally, the original connection is returned unchanged.
func ensureAgentUpToDate(ctx context.Context, conn *grpcclient.AgentConnection, versionResp *agentpb.GetAgentVersionResponse, nightly bool) (*grpcclient.AgentConnection, error) {
	agentVer := versionResp.GetVersion()

	fmt.Printf("Agent version: %s — checking for updates...\n", agentVer)

	latestVer, _, err := resolveAgentVersionFn(nightly)
	if err != nil {
		fmt.Printf("Could not check for agent updates: %v\n", err)
		return conn, nil
	}

	// For nightly builds, update whenever the device isn't already running that
	// exact tag — a semver comparison would incorrectly treat nightly pre-release
	// tags as older than a stable release of the same base version.
	alreadyCurrent := nightly && latestVer == agentVer ||
		!nightly && version.CompareVersions(latestVer, agentVer) <= 0
	if alreadyCurrent {
		fmt.Printf("Agent is up to date (%s)\n", agentVer)
		return conn, nil
	}
	next, _, err := updateAgentTo(ctx, conn, versionResp, latestVer, nightly)
	if next == conn {
		fmt.Println("Continuing with the OS update.")
	}
	return next, err
}

// updateAgentTo installs the channel's latest agent (latestVer names it) and
// returns the connection to it, or conn when the device refuses or pauses.
// The SHA identifies a possible upload even when its verdict could not be read.
func updateAgentTo(ctx context.Context, conn *grpcclient.AgentConnection, versionResp *agentpb.GetAgentVersionResponse, latestVer string, nightly bool) (*grpcclient.AgentConnection, string, error) {
	agentVer := versionResp.GetVersion()
	fmt.Printf("Updating agent: %s → %s\n", agentVer, latestVer)
	sha, err := performAgentUpdateFn(ctx, conn, versionResp.GetOs(), versionResp.GetCpuArchitecture(), nightly)
	unconfirmed := errors.Is(err, errAgentUpdateUnconfirmed)
	if err != nil && !unconfirmed {
		var refused *agentCheckRefusedError
		var paused *agentUpdatesPausedError
		if errors.As(err, &refused) || errors.As(err, &paused) {
			fmt.Printf("%v; the device kept agent %s.\n", err, agentVer)
			return conn, "", nil
		}
		return nil, "", fmt.Errorf("agent update failed: %w", err)
	}
	conn.Close()

	fmt.Println("Waiting for agent to restart...")
	reconnect := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return reconnectAgentAfterRestart(ctx, conn)
	}
	if unconfirmed {
		// A restart can race the upload acknowledgement. Check the supervisor
		// verdict or, on older agents, the running binary before continuing.
		verdict, next, verifyErr := awaitAgentVerdict(ctx, nil, reconnect, sha, announceAgentCheck(os.Stdout))
		if verifyErr == nil && !verdict.Supervised {
			_, verifyErr = verifyAgentAfterUpdate(ctx, next.AgentService, sha, latestVer, agentVerifyWaitOptions{Timeout: agentRestartTimeoutForConn(next, versionResp.GetOs())})
		}
		if verifyErr != nil {
			if next != nil {
				next.Close()
			}
			return nil, sha, fmt.Errorf("could not confirm the agent update after losing the upload acknowledgement: %w", verifyErr)
		}
		return next, sha, nil
	}
	// The OS update must not start while the new agent is on trial.
	next, err := confirmAgentAfterRestart(ctx, versionResp.GetSupervision() != nil, reconnect, sha, os.Stdout)
	return next, sha, err
}

// How many times, and how far apart, the agent take-back is tried; seams for tests.
var (
	takeBackAttempts   = 3
	takeBackRetryDelay = 15 * time.Second
)

// takeAgentBackToRelease replaces a nightly agent with the release once a stable
// update has replaced a nightly or PR image: the device keeps an agent newer than
// the image's own. The upload can drop, so each try first asks the device which
// agent runs, and a failed try is tried again. The OS update already succeeded,
// so a failure only warns.
func takeAgentBackToRelease(ctx context.Context, prior *grpcclient.AgentConnection) {
	manifest, err := fetchAgentManifest()
	if err != nil {
		fmt.Printf("Could not check the agent after the OS update: %v\n", err)
		return
	}
	release := manifest.Latest
	var attemptedSHA string
	var last error
	for try := 0; try <= takeBackAttempts; try++ {
		if try > 0 {
			if ctx.Err() != nil {
				return
			}
			fmt.Printf("Agent not switched yet; checking the device again in %s...\n", takeBackRetryDelay)
			if sleepContext(ctx, takeBackRetryDelay) != nil {
				return
			}
		}
		conn, ver, err := runningAgent(ctx, prior)
		if err != nil {
			last = err
			continue
		}
		// The supervisor may have rolled back while the device was unreachable.
		// A rejection of a different binary says nothing about this upload.
		sup := ver.GetSupervision()
		if attemptedSHA != "" && sup.GetUpdateSha256() == attemptedSHA && sup.GetUpdateState() == agentpb.AgentUpdateState_AGENT_UPDATE_STATE_REJECTED {
			conn.Close()
			fmt.Printf("The OS is back on the release, but the device rejected the agent update (%s) and runs agent %s.\n", sup.GetReason(), ver.GetVersion())
			return
		}
		// Only downgrade a known nightly. A missing entry or flag is inconclusive.
		// The device takes an upload while it re-checks the nightly after the OS update.
		if release == "" || !manifest.Versions[ver.GetVersion()].IsNightly || !agentAheadOfRelease(ver.GetVersion(), release) {
			conn.Close()
			if try == 0 || ver.GetVersion() != release {
				return
			}
			// The release on trial can still roll back: it has not switched yet.
			if sup.GetRole() == agentpb.AgentRole_AGENT_ROLE_TRIAL {
				last = fmt.Errorf("the device is still testing agent %s", release)
				continue
			}
			fmt.Printf("Agent is back on the release (%s).\n", release)
			return
		}
		if try == takeBackAttempts {
			conn.Close()
			fmt.Printf("The OS is back on the release, but the device still runs agent %s (%v).\n", ver.GetVersion(), last)
			return
		}
		next, sha, err := updateAgentTo(ctx, conn, ver, release, false)
		if sha != "" {
			attemptedSHA = sha
		}
		conn.Close()
		next.Close()
		var rejected *agentRejectedError
		if errors.As(err, &rejected) || errors.Is(err, errAgentUploadRefused) {
			fmt.Printf("The OS is back on the release, but the device kept agent %s: %v\n", ver.GetVersion(), err)
			return
		}
		if err == nil {
			// updateAgentTo has told the user the outcome.
			return
		}
		last = err
	}
	fmt.Printf("The OS is back on the release, but the agent switch is not confirmed (%v). Check it later with 'wendy device info'.\n", last)
}

// runningAgent connects to the device and asks which agent it runs.
func runningAgent(ctx context.Context, prior *grpcclient.AgentConnection) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := dialOSUpdateAgent(probeCtx, prior)
	if err != nil {
		return nil, nil, err
	}
	ver, err := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, ver, nil
}

// Seams over the release lookup and download, the upload and the OS step for tests.
var (
	resolveAgentVersionFn  = resolveAgentVersion
	resolveAgentArtifactFn = resolveAgentArtifact
	performAgentUpdateFn   = performAgentUpdate
	maybeCheckOSUpdateFn   = maybeCheckOSUpdate
)

// Seams over linklocal for tests.
var (
	artifactListenFn    = linklocal.Listen
	linkLocalSourceIPFn = linklocal.SourceIP
)

// serveLocalArtifact starts a temporary HTTP server bound to localIP that
// serves the file at localPath. It returns the URL at which the file is
// accessible and a cleanup function that shuts down the server.
func serveLocalArtifact(localPath, localIP string) (string, func(), error) {
	listener, err := artifactListenFn(context.Background(), net.JoinHostPort(localIP, "0"))
	if err != nil {
		return "", nil, fmt.Errorf("starting file server: %w", err)
	}

	_, portStr, _ := net.SplitHostPort(listener.Addr().String())
	fileName := filepath.Base(localPath)
	escapedFileName := url.PathEscape(fileName)
	urlPath := artifactURLPath(localPath)

	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		listener.Close()
		return "", nil, fmt.Errorf("generating token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	servedURL := "http://" + net.JoinHostPort(ipForURL(localIP), portStr) + "/" + urlPath + "/" + token + "/" + escapedFileName

	mux := http.NewServeMux()
	mux.HandleFunc("/"+urlPath+"/"+token+"/"+escapedFileName, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, localPath)
	})
	server := &http.Server{Handler: mux}
	go server.Serve(listener) //nolint:errcheck

	cleanup := func() {
		server.Close()
		listener.Close()
	}
	return servedURL, cleanup, nil
}

// downloadArtifactToTemp downloads a remote artifact URL to a temporary file,
// showing a progress bar only on an interactive terminal outside JSON mode.
// The caller is responsible for removing the file. Like OS images, the
// multi-gigabyte artifact has no whole-transfer deadline and resumes after a
// dropped or stalled connection (see downloadToFile).
func downloadArtifactToTemp(artifactURL string) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	img := &imageInfo{DownloadURL: artifactURL}

	cacheDir, err := osCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolving cache dir: %w", err)
	}
	// Preserve the artifact's real extension (.wendy) so the locally served
	// filename matches the artifact type; the device's install backend keys
	// off it.
	tmpFile, err := os.CreateTemp(cacheDir, "wendyos-*"+artifactSuffix(artifactURL))
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}

	// CI and JSON callers must not require /dev/tty. Stream synchronously so
	// transfer errors are returned directly and no background writer outlives
	// cleanup of a failed download.
	if jsonOutput || !isInteractiveTerminal() {
		if err := downloadToFile(ctx, img, tmpFile, func(int64, int64) {}); err != nil {
			tmpFile.Close()
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("downloading: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("closing artifact: %w", err)
		}
		return tmpFile.Name(), nil
	}

	prog := tui.NewProgress("Downloading artifact...")
	p := tui.NewProgressProgram(prog)
	sendProgress := throttledProgress(p, 33*time.Millisecond)

	go func() {
		p.Send(tui.ProgressDoneMsg{Err: downloadToFile(ctx, img, tmpFile, sendProgress)})
	}()

	finalModel, err := tui.RunProgram(p)
	if err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("progress TUI: %w", err)
	}

	// Comma-ok rather than a bare assertion: a bubbletea program can return a
	// different final model (e.g. when it is killed), and panicking mid-download
	// would leave the temp file behind with no diagnosable error.
	model, ok := finalModel.(tui.ProgressModel)
	if !ok {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("progress TUI returned an unexpected model %T", finalModel)
	}
	if model.Err() != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", model.Err()
	}

	tmpFile.Close()
	return tmpFile.Name(), nil
}

// osUpdateThroughCloud also handles the legacy cloud command wrapper. Default
// and picker selections retain their transport on conn, not in the context.
func osUpdateThroughCloud(ctx context.Context, conn *grpcclient.AgentConnection) bool {
	_, cloudCommand := cloudDeviceConfigFromContext(ctx)
	return cloudCommand || isCloudConnection(conn)
}

func validateLocalOSArtifactConnection(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if osUpdateThroughCloud(ctx, conn) {
		return fmt.Errorf("%s is connected through a cloud tunnel and cannot fetch a locally served artifact; use --artifact-url with a device-accessible URL, or connect directly over LAN or USB", conn.Host)
	}
	if isLoopbackHost(conn.Host) {
		return fmt.Errorf("%s reaches this machine over loopback, so it cannot fetch a locally served artifact; "+
			"pass --pr or --artifact-url and let the device download it directly", conn.Host)
	}
	return nil
}

// shouldServeOSArtifactLocally preserves the local fallback for isolated links.
// WiFi is only one possible internet connection: cloud devices and NAT guests
// should fetch the URL themselves, as should devices with an Ethernet address.
// An address does not prove internet access; it is reason to try the URL rather
// than downloading the image on the CLI based solely on disconnected WiFi.
func shouldServeOSArtifactLocally(ctx context.Context, conn *grpcclient.AgentConnection, versionResp *agentpb.GetAgentVersionResponse) bool {
	if osUpdateThroughCloud(ctx, conn) || isLoopbackHost(conn.Host) {
		return false
	}
	for _, iface := range versionResp.GetNetworkInterfaces() {
		for _, addr := range iface.GetIpAddresses() {
			if ip := net.ParseIP(addr); ip != nil && ip.IsGlobalUnicast() {
				return false
			}
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wifi, err := conn.AgentService.GetWiFiStatus(probeCtx, &agentpb.GetWiFiStatusRequest{})
	// Missing WiFi support or a failed probe leaves connectivity unknown.
	return err == nil && !wifi.GetConnected()
}
