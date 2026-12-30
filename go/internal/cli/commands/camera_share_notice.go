package commands

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/camerashare"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// cameraShareNoticeTimeout bounds the hardware call behind the notice; the
// line is a courtesy and must never hold up a deploy.
const cameraShareNoticeTimeout = 3 * time.Second

func anyCameraShared(cfgs []*appconfig.AppConfig) bool {
	for _, cfg := range cfgs {
		if cfg != nil && appconfig.CameraShareChoice(cfg.Entitlements) == appconfig.CameraShareShared {
			return true
		}
	}
	return false
}

// sharedCameraModeKey is the property under which the agent reports a
// camera's mode for a node of the given format.
func sharedCameraModeKey(format string) string {
	if format == appconfig.CameraFormats[0] {
		return camerashare.KeyMode
	}
	return camerashare.KeyModeOfFormat(format)
}

// cameraNameOf takes the camera's name out of a hardware row's description,
// "<name> (video<N>)".
func cameraNameOf(description string) string {
	if i := strings.LastIndex(description, " (video"); i >= 0 {
		return description[:i]
	}
	return description
}

type cameraRow = agentpb.ListHardwareCapabilitiesResponse_HardwareCapability

func cameraIdentityOf(c *cameraRow) appconfig.CameraIdentity {
	return appconfig.CameraIdentity{
		Path:     c.GetDevicePath(),
		StableID: c.GetProperties()[camerashare.KeyStableID],
		Name:     cameraNameOf(c.GetDescription()),
	}
}

// agentGeneration is what the agent that listed a device's camera rows does
// with a camera entitlement's format, stamp and allowlist, as far as its rows
// tell.
type agentGeneration int

const (
	// agentUndetermined shares no camera present and says no more: it is one
	// of the two generations below.
	agentUndetermined agentGeneration = iota
	// agentWithoutNodeSettings reports only share_mode. Every camera it shares
	// gets pictures stamped with capture times: it reads no format, stamp or
	// allowlist.
	agentWithoutNodeSettings
	// agentMatchingPathOrName reports a mode or a reason per format, and
	// matches an allowlist entry only against a camera's exact device path or
	// exact name.
	agentMatchingPathOrName
	// agentMatchingStableIDs puts the stable_id key on the rows of the cameras
	// it lists, and also matches stable ids and "v4l2:" paths.
	agentMatchingStableIDs
)

func agentGenerationOf(cams []*cameraRow) agentGeneration {
	generation := agentUndetermined
	for _, c := range cams {
		props := c.GetProperties()
		if _, keyed := props[camerashare.KeyStableID]; keyed {
			return agentMatchingStableIDs
		}
		for _, format := range appconfig.CameraFormats[1:] {
			if props[camerashare.KeyModeOfFormat(format)] != "" || props[camerashare.KeyUnavailableOfFormat(format)] != "" {
				generation = agentMatchingPathOrName
			}
		}
		if generation == agentUndetermined && props[camerashare.KeyMode] != "" {
			generation = agentWithoutNodeSettings
		}
	}
	return generation
}

// nodeSettingsOf resolves a camera's node settings as its agent will.
func nodeSettingsOf(entitlements []appconfig.Entitlement, c *cameraRow, generation agentGeneration) (format, stamp string, preset appconfig.EncodePreset, conflicts []string) {
	switch generation {
	case agentMatchingStableIDs:
		return appconfig.CameraNodeSettings(entitlements, cameraIdentityOf(c))
	case agentWithoutNodeSettings:
		return appconfig.CameraFormats[0], appconfig.CameraStamps[0], appconfig.EncodePresetUnset, nil
	}
	return appconfig.CameraNodeSettingsByPathOrName(entitlements, c.GetDevicePath(), cameraNameOf(c.GetDescription()))
}

// entryNames reports whether the camera's agent matches an allowlist entry to
// the camera, or would if it read allowlists.
func entryNames(entry string, c *cameraRow, generation agentGeneration) bool {
	if generation == agentMatchingStableIDs {
		return cameraIdentityOf(c).NamedBy(entry)
	}
	return entry != "" && (entry == c.GetDevicePath() || entry == cameraNameOf(c.GetDescription()))
}

// servedNodeOf returns the format and mode of the node the agent gives an app
// that asks for asked: the first format the camera can be declared in. Both
// are "" for a camera that is not shared through a node.
func servedNodeOf(c *cameraRow, asked string) (served, mode string) {
	for _, format := range appconfig.CameraFormatsServedFor(asked) {
		if mode := c.GetProperties()[sharedCameraModeKey(format)]; mode != "" {
			return format, mode
		}
	}
	return "", ""
}

// sizeOfMode takes the size out of a mode as a camera row gives it, such as
// "1280x720 YUYV, 30 fps".
func sizeOfMode(mode string) (appconfig.CameraSize, bool) {
	size, _, _ := strings.Cut(mode, " ")
	return appconfig.ParseCameraSize(size)
}

// modeAt is a row's mode as it reads for a node of another size. The rate is
// left out: the row gives it for the default size alone.
func modeAt(mode string, size appconfig.CameraSize) string {
	_, layout, _ := strings.Cut(mode, " ")
	if rate := strings.LastIndex(layout, ", "); rate >= 0 {
		layout = layout[:rate]
	}
	return size.String() + " " + layout
}

func largerCameraSize(a, b appconfig.CameraSize) appconfig.CameraSize {
	pa, pb := uint64(a.Width)*uint64(a.Height), uint64(b.Width)*uint64(b.Height)
	if pb > pa || (pb == pa && b.Width > a.Width) {
		return b
	}
	return a
}

// nodeSizeOf returns the size the agent makes an app's node of the served
// format at, and what to say of it: every app has a size for the camera, the
// one its entitlement states or the default one, and the camera is captured
// at the largest size the apps on it need captured. Pictures, and H.264 the
// device encodes, have a stated size the camera does not list by scaling
// down from the smallest size it lists that covers it, which the row's
// camerashare.KeySizes tells; the camera's own frames have only a size it
// lists. A pixels node is at its app's size, scaled down when the capture is
// larger; a node of the camera's own frames is at the capture's size; and a
// node of H.264 the device encodes is at the largest size among the apps that
// ask for H.264. The other apps' sizes are read from the camera's share
// state; self is the app's own container, whose node the deploy replaces. ok
// is false for a row whose mode gives no size.
func nodeSizeOf(c *cameraRow, served, mode string, stated appconfig.CameraSize, self string) (size appconfig.CameraSize, notes []string, ok bool) {
	props := c.GetProperties()
	usual, ok := sizeOfMode(mode)
	if !ok {
		return appconfig.CameraSize{}, nil, false
	}
	listed := camerashare.ParseSizes(props[camerashare.KeySizes])
	lists := func(size appconfig.CameraSize) bool {
		return len(listed) == 0 || slices.Contains(listed, [2]uint32{size.Width, size.Height})
	}
	covering := func(size appconfig.CameraSize) (appconfig.CameraSize, bool) {
		w, h, covered := camerashare.CoveringSize(listed, size.Width, size.Height)
		return appconfig.CameraSize{Width: w, Height: h}, covered
	}
	ownH264 := props[sharedCameraModeKey(appconfig.CameraFormatH264)] == props[sharedCameraModeKey(appconfig.CameraFormatNative)]
	derived := served == appconfig.CameraFormatPixels || (served == appconfig.CameraFormatH264 && !ownH264)
	// needs is the size the camera is captured at for this app: its own, or
	// the listed size its own is scaled down from.
	own, needs := usual, usual
	switch {
	case stated == (appconfig.CameraSize{}) || stated == usual:
	case stated.Width > camerashare.MaxNodeWidth || stated.Height > camerashare.MaxNodeHeight:
		notes = append(notes, camerashare.DescribeSizeServedInstead(stated.String(), usual.String(), camerashare.SizeAboveLimit))
	case len(listed) == 0 && derived:
		own, needs = stated, stated
		notes = append(notes, fmt.Sprintf("the size stated; a size the camera does not list is scaled down from the smallest size it lists that covers it, or served at %s when none does, and the node's status then says so", usual))
	case len(listed) == 0:
		own, needs = stated, stated
		notes = append(notes, fmt.Sprintf("the size stated; a size the camera does not list is served at %s instead, and the node's status then says so", usual))
	case lists(stated):
		own, needs = stated, stated
	case derived:
		if cover, covered := covering(stated); covered {
			own, needs = stated, cover
		} else {
			notes = append(notes, camerashare.DescribeSizeServedInstead(stated.String(), usual.String(), camerashare.SizeNotCovered))
		}
	default:
		notes = append(notes, camerashare.DescribeSizeServedInstead(stated.String(), usual.String(), camerashare.OwnFramesNotScaled))
	}
	capture, encoded := needs, own
	for _, node := range camerashare.NodesInState(props[camerashare.KeyState]) {
		if node.App == self {
			continue
		}
		theirs, sized := appconfig.ParseCameraSize(node.Size)
		if !sized {
			theirs = usual
		}
		captured := theirs
		if cover, covered := covering(theirs); !lists(theirs) && covered {
			captured = cover
		}
		capture = largerCameraSize(capture, captured)
		if node.Format == appconfig.CameraFormatH264 {
			encoded = largerCameraSize(encoded, theirs)
		}
	}
	switch {
	case served == appconfig.CameraFormatPixels:
		size = own
		switch {
		case capture == own:
		case capture == needs:
			notes = append(notes, camerashare.DescribeScaledToSize(capture.String(), own.String()))
		default:
			notes = append(notes, camerashare.DescribeScaledDown(capture.String()))
		}
	case served == appconfig.CameraFormatH264 && !ownH264:
		size = encoded
	default:
		size = capture
	}
	if served != appconfig.CameraFormatPixels && size != own {
		notes = append(notes, camerashare.DescribeLargerNode(size.String(), own.String()))
	}
	return size, notes, true
}

func sharedThroughANode(c *cameraRow) bool {
	return slices.ContainsFunc(appconfig.CameraFormats, func(format string) bool {
		return c.GetProperties()[sharedCameraModeKey(format)] != ""
	})
}

// agentSharesCameras reports whether the agent's rows say camera sharing is in
// effect, with or without a camera that can be shared.
func agentSharesCameras(cams []*cameraRow) bool {
	return agentGenerationOf(cams) != agentUndetermined || slices.ContainsFunc(cams, func(c *cameraRow) bool {
		return c.GetProperties()[camerashare.KeyUnavailable] != ""
	})
}

func sharingConfigs(cfgs []*appconfig.AppConfig) []*appconfig.AppConfig {
	var sharing []*appconfig.AppConfig
	for _, cfg := range cfgs {
		if cfg != nil && appconfig.CameraShareChoice(cfg.Entitlements) == appconfig.CameraShareShared {
			sharing = append(sharing, cfg)
		}
	}
	return sharing
}

func appendOnce(lines []string, line string) []string {
	if slices.Contains(lines, line) {
		return lines
	}
	return append(lines, line)
}

// cameraShareNotice returns the one line telling the developer that the app
// will share the camera(s) the agent reports a shared mode for, with the mode,
// format and stamp of the node each config's entitlements give it. A camera
// the agent cannot declare in the format asked for is served in another
// format, and its entry says so with the agent's reason. The mode is at the
// size the node is made at, and the entry says when its pictures are scaled
// down from a larger capture, when the node is larger than its app's size
// because another app asked for more, and when a stated size is not served.
// The line is "" when
// nothing will be shared: no config asks for sharing, or no camera row carries
// a share mode (an older agent, or no shareable camera).
func cameraShareNotice(cfgs []*appconfig.AppConfig, cams []*cameraRow) string {
	generation := agentGenerationOf(cams)
	var entries []string
	for _, c := range cams {
		for _, cfg := range sharingConfigs(cfgs) {
			asked, stamp, _, _ := nodeSettingsOf(cfg.Entitlements, c, generation)
			served, mode := servedNodeOf(c, asked)
			if mode == "" {
				continue
			}
			instead := ""
			if served != asked {
				why := c.GetProperties()[camerashare.KeyUnavailableOfFormat(asked)]
				if why == "" {
					why = "the agent on this device does not offer that format"
				}
				instead = fmt.Sprintf(" (asked for %s; serving %s because %s)", asked, served, why)
			}
			stated := appconfig.CameraNodeSize(cfg.Entitlements, cameraIdentityOf(c))
			if size, notes, ok := nodeSizeOf(c, served, mode, stated, cfg.ContainerName()); ok {
				if usual, _ := sizeOfMode(mode); size != usual {
					mode = modeAt(mode, size)
				}
				if len(notes) > 0 {
					instead += " (" + strings.Join(notes, "; ") + ")"
				}
			}
			entries = appendOnce(entries, fmt.Sprintf("%s at %s, format %s, stamp %s%s", c.GetDescription(), mode, served, stamp, instead))
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return fmt.Sprintf("Camera: this app shares %s. For the real device (its own formats, sizes and controls), set \"mode\": \"direct\" on the camera entitlement.", strings.Join(entries, "; "))
}

// presetTheEncoderWillRunAt says, as a clause between commas, at which preset
// the encoder of a camera's h264 node will run for an app that states one, or
// none. It is "" for a row whose agent does not say it applies presets to that
// encoder.
func presetTheEncoderWillRunAt(c *cameraRow, stated appconfig.EncodePreset) string {
	fallback := c.GetProperties()[camerashare.KeyH264DefaultPreset]
	if fallback == "" {
		return ""
	}
	return ", " + camerashare.DescribeEncoderPreset(stated.String(), fallback) + ","
}

// cameraSoftwareEncoderNotices returns one line for each camera whose node
// for one of the configs is H.264 that the device's agent says it makes with a
// software encoder, with the preset where the agent applies one. An agent that
// does not say so gets none.
func cameraSoftwareEncoderNotices(cfgs []*appconfig.AppConfig, cams []*cameraRow) []string {
	generation := agentGenerationOf(cams)
	var lines []string
	for _, c := range cams {
		encoder, software := camerashare.SoftwareEncoderOf(c.GetProperties()[camerashare.KeyH264Encoder])
		if !software {
			continue
		}
		for _, cfg := range sharingConfigs(cfgs) {
			asked, _, preset, _ := nodeSettingsOf(cfg.Entitlements, c, generation)
			if served, _ := servedNodeOf(c, asked); served == appconfig.CameraFormatH264 {
				lines = appendOnce(lines, fmt.Sprintf("Camera: %s: its H.264 is encoded in software (%s)%s on this device for as long as this app reads its node. "+
					"\"format\": \"native\" or \"pixels\" run no encoder.", c.GetDescription(), encoder, presetTheEncoderWillRunAt(c, preset)))
			}
		}
	}
	return lines
}

// cameraPresetNotices returns a line for each camera whose h264 node an app
// states a preset for that the device does not apply, with the agent's reason.
// A row that gives none gets no line.
func cameraPresetNotices(cfgs []*appconfig.AppConfig, cams []*cameraRow) []string {
	generation := agentGenerationOf(cams)
	var lines []string
	for _, c := range cams {
		why := c.GetProperties()[camerashare.KeyH264PresetIgnored]
		if why == "" {
			continue
		}
		for _, cfg := range sharingConfigs(cfgs) {
			asked, _, preset, _ := nodeSettingsOf(cfg.Entitlements, c, generation)
			if served, _ := servedNodeOf(c, asked); served == appconfig.CameraFormatH264 && preset != appconfig.EncodePresetUnset {
				lines = appendOnce(lines, fmt.Sprintf("Camera: %s: %s.", c.GetDescription(), camerashare.DescribePresetNotApplied(preset.String(), why)))
			}
		}
	}
	return lines
}

// cameraSettingsConflictNotices returns one line for each shared camera whose
// entries differ on a setting as the device's agent matches them, in the
// resolver's sentences. An agent built with this resolver logs the same ones
// and keeps them in the camera's share state.
func cameraSettingsConflictNotices(cfgs []*appconfig.AppConfig, cams []*cameraRow) []string {
	generation := agentGenerationOf(cams)
	var lines []string
	for _, c := range cams {
		if !sharedThroughANode(c) {
			continue
		}
		for _, cfg := range sharingConfigs(cfgs) {
			if _, _, _, conflicts := nodeSettingsOf(cfg.Entitlements, c, generation); len(conflicts) > 0 {
				lines = appendOnce(lines, fmt.Sprintf("Camera: %s: %s.", c.GetDescription(), strings.Join(conflicts, "; ")))
			}
		}
	}
	return lines
}

// isLaterSpelling reports whether an allowlist entry is written in a form
// only an agent that matches stable ids reads: a path after "v4l2:", or a
// stable id with its scheme.
func isLaterSpelling(entry string) bool {
	return slices.ContainsFunc([]string{"v4l2:", "by-id:", "by-path:"}, func(scheme string) bool { return strings.HasPrefix(entry, scheme) })
}

// cameraAllowlistNotices returns a line for each allowlist entry of a sharing
// config that configures no node: one that selects no shared camera, or names
// a camera the app reads without a share node. Against an agent that matches
// only a device path or a name, the entries written in a later spelling share
// one line that says so. It returns nothing for an agent that reads no
// allowlist: agentWithoutNodeSettingsNotice speaks for that one.
func cameraAllowlistNotices(cfgs []*appconfig.AppConfig, cams []*cameraRow) []string {
	generation := agentGenerationOf(cams)
	if generation == agentWithoutNodeSettings {
		return nil
	}
	var lines, laterSpellings []string
	for _, cfg := range sharingConfigs(cfgs) {
		for _, entry := range appconfig.CameraAllowlistEntries(cfg.Entitlements) {
			var named []*cameraRow
			for _, c := range cams {
				if entryNames(entry, c, generation) {
					named = append(named, c)
				}
			}
			switch {
			case slices.ContainsFunc(named, sharedThroughANode):
			case len(named) > 0:
				why := ""
				if reason := named[0].GetProperties()[camerashare.KeyUnavailable]; reason != "" {
					why = " (" + reason + ")"
				}
				lines = appendOnce(lines, fmt.Sprintf("Camera: allowlist entry %q names %s, which is not shared through a node%s, so the entry configures nothing.",
					entry, named[0].GetDescription(), why))
			case generation == agentMatchingPathOrName && isLaterSpelling(entry):
				laterSpellings = appendOnce(laterSpellings, fmt.Sprintf("%q", entry))
			default:
				lines = appendOnce(lines, fmt.Sprintf("Camera: allowlist entry %q selects no shared camera's node on this device, so its entitlement's format and stamp reach none. "+
					"\"wendy device camera list --json\" prints each camera's stable_id, path and name.", entry))
			}
		}
	}
	if len(laterSpellings) > 0 {
		lines = append(lines, fmt.Sprintf("Camera: the agent on this device predates stable id and \"v4l2:\" allowlist entries and matches an entry only against a camera's device path or name, "+
			"so these select no camera's node: %s. Update the agent, or name the camera by its device path or name.", strings.Join(laterSpellings, ", ")))
	}
	return lines
}

// agentWithoutNodeSettingsNotice returns the line for an app that sets a
// camera entry's format, stamp, size, preset or allowlist on a device whose agent
// reads none of them, and "" otherwise.
func agentWithoutNodeSettingsNotice(cfgs []*appconfig.AppConfig, cams []*cameraRow) string {
	if agentGenerationOf(cams) != agentWithoutNodeSettings {
		return ""
	}
	for _, cfg := range sharingConfigs(cfgs) {
		for _, e := range cfg.Entitlements {
			isCamera := e.Type == appconfig.EntitlementCamera || e.Type == appconfig.EntitlementVideo
			if isCamera && (e.Format != "" || e.Stamp != "" || e.Size != "" || e.Preset != "" || len(e.Allowlist) > 0) {
				return "Camera: the agent on this device does not read a camera entitlement's format, stamp, size, preset or allowlist: " +
					"every shared camera's node carries pictures at the default size, stamped with the capture time, until the agent is updated."
			}
		}
	}
	return ""
}

// printCameraShareNotice prints the notice when the agent says the app's
// camera will be shared, then which of its nodes a software encoder feeds,
// which stated presets are not applied, what its entries disagree on and which
// allowlist entries configure nothing.
// Any failure or delay prints nothing, and so does an agent whose rows say
// nothing of sharing.
func printCameraShareNotice(ctx context.Context, conn *grpcclient.AgentConnection, cfgs ...*appconfig.AppConfig) {
	if !anyCameraShared(cfgs) || conn == nil || conn.AgentService == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, cameraShareNoticeTimeout)
	defer cancel()
	category := "camera"
	resp, err := conn.AgentService.ListHardwareCapabilities(ctx, &agentpb.ListHardwareCapabilitiesRequest{CategoryFilter: &category})
	if err != nil || !agentSharesCameras(resp.GetCapabilities()) {
		return
	}
	var lines []string
	if line := cameraShareNotice(cfgs, resp.GetCapabilities()); line != "" {
		lines = append(lines, line)
	}
	lines = append(lines, cameraSoftwareEncoderNotices(cfgs, resp.GetCapabilities())...)
	lines = append(lines, cameraPresetNotices(cfgs, resp.GetCapabilities())...)
	if line := agentWithoutNodeSettingsNotice(cfgs, resp.GetCapabilities()); line != "" {
		lines = append(lines, line)
	}
	lines = append(lines, cameraSettingsConflictNotices(cfgs, resp.GetCapabilities())...)
	lines = append(lines, cameraAllowlistNotices(cfgs, resp.GetCapabilities())...)
	for _, line := range lines {
		cliNotice("%s", line)
	}
}
