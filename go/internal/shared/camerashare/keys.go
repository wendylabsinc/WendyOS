// Package camerashare names the hardware-capability properties through which
// the agent reports camera sharing, so the agent and the CLI agree on them.
package camerashare

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// KeyMode is how a shared camera is captured, e.g. "1280x720 YUYV, 30 fps".
	KeyMode = "share_mode"
	// KeyUnavailable is the reason a camera is not shared.
	KeyUnavailable = "share_unavailable"
	// KeyWith lists the apps sharing the camera, e.g. "cv-a, cv-b".
	KeyWith = "shared_with"
	// KeyState gives each sharing app's node settings and state, e.g.
	// "cv-a [format pixels, stamp time] (reading), cv-b [format native, stamp frame] (idle)".
	KeyState = "share_state"
	// KeyStableID is the camera's stable id as the camera list gives it, e.g.
	// "by-id:usb-046d_HD_Pro_Webcam_C920-video-index0", and empty for a camera
	// without one. An entitlement's allowlist may name the camera by it. An
	// agent that matches allowlist entries by stable id and by "v4l2:" path
	// sets the key on the row of every camera in its video listing, and an
	// agent from before that on none. A row for a node the listing leaves out,
	// such as a camera's metadata node, never has it.
	KeyStableID = "stable_id"
	// KeyH264Encoder names the element that makes the camera's H.264 on this
	// device and what kind it is, e.g. "x264enc (software)". A row has it
	// only for a camera the agent shares with an h264 mode and encodes in
	// software. A camera that produces H.264 itself, an element that is not
	// known to be software, and an agent from before the key set none.
	KeyH264Encoder = "h264_encoder"
	// KeyH264DefaultPreset is the preset the encoder of the camera's h264
	// mode runs at when no consumer of the camera states one, e.g.
	// "ultrafast". A row has it only where the agent applies a stated preset:
	// that mode is made by an encoder that takes one.
	KeyH264DefaultPreset = "h264_default_preset"
	// KeyH264PresetIgnored is why a preset stated for the camera's h264 node
	// is not applied, e.g. "this device encodes with nvv4l2h264enc, which
	// takes no preset". A row with an h264 mode has this key or
	// KeyH264DefaultPreset.
	KeyH264PresetIgnored = "h264_preset_ignored"
	// KeySizes lists the sizes an app's entitlement can state for the camera's
	// node, each with the rate the camera is captured at there, smallest
	// first, e.g. "640x480@30, 1280x720@30, 1920x1080@30". A row of a camera
	// that is shared has this key or KeySizesUnavailable, and neither from an
	// agent that does not read an entitlement's size.
	KeySizes = "share_sizes"
	// KeySizesUnavailable is why no size can be stated for a shared camera,
	// whose nodes are then all made at the size of KeyMode.
	KeySizesUnavailable = "share_sizes_unavailable"
	// KeySize is the size and rate the camera is captured at for the apps
	// under KeyWith, e.g. "1920x1080@30". A camera is captured at one size, so
	// a node made for another app while they share it has that size too.
	KeySize = "shared_size"
)

// SizeAtRate is one entry of KeySizes or the value of KeySize.
type SizeAtRate struct{ Width, Height, FPS uint32 }

// Size reads "1920x1080".
func (s SizeAtRate) Size() string { return fmt.Sprintf("%dx%d", s.Width, s.Height) }

func (s SizeAtRate) String() string { return fmt.Sprintf("%s@%d", s.Size(), s.FPS) }

// FormatSizes is the value of KeySizes for sizes.
func FormatSizes(sizes []SizeAtRate) string {
	entries := make([]string, len(sizes))
	for i, size := range sizes {
		entries[i] = size.String()
	}
	return strings.Join(entries, ", ")
}

// ParseSizes reads a KeySizes or KeySize value, leaving out any entry it
// cannot read.
func ParseSizes(value string) []SizeAtRate {
	var sizes []SizeAtRate
	for _, entry := range strings.Split(value, ",") {
		size, rate, _ := strings.Cut(strings.TrimSpace(entry), "@")
		width, height, _ := strings.Cut(size, "x")
		w, errW := strconv.ParseUint(width, 10, 32)
		h, errH := strconv.ParseUint(height, 10, 32)
		fps, errFPS := strconv.ParseUint(rate, 10, 32)
		if errW == nil && errH == nil && errFPS == nil && w > 0 && h > 0 {
			sizes = append(sizes, SizeAtRate{uint32(w), uint32(h), uint32(fps)})
		}
	}
	return sizes
}

// Mode is a KeyMode value read back: "1280x720 YUYV, 30 fps" is 1280 by 720
// in the layout YUYV at 30 frames a second.
type Mode struct {
	Width, Height uint32
	Fourcc        string
	FPS           uint32
}

// String is the KeyMode value of the mode; the fourcc is trimmed.
func (m Mode) String() string {
	return fmt.Sprintf("%dx%d %s, %d fps", m.Width, m.Height, strings.TrimSpace(m.Fourcc), m.FPS)
}

// Size reads "1280x720".
func (m Mode) Size() string { return fmt.Sprintf("%dx%d", m.Width, m.Height) }

// ParseMode reads a KeyMode value, and reports false for one that is not
// written as Mode.String writes it.
func ParseMode(value string) (Mode, bool) {
	size, rest, sized := strings.Cut(value, " ")
	fourcc, rate, rated := strings.Cut(rest, ", ")
	width, height, _ := strings.Cut(size, "x")
	fps, counted := strings.CutSuffix(rate, " fps")
	w, errW := strconv.ParseUint(width, 10, 32)
	h, errH := strconv.ParseUint(height, 10, 32)
	f, errFPS := strconv.ParseUint(fps, 10, 32)
	if !sized || !rated || !counted || fourcc == "" || errW != nil || errH != nil || errFPS != nil {
		return Mode{}, false
	}
	return Mode{Width: uint32(w), Height: uint32(h), Fourcc: fourcc, FPS: uint32(f)}, true
}

// DescribeSizeServed says that a node is made at a size that is neither the
// one its app's entitlement states (asked, "" for none) nor the default one,
// with the reason.
func DescribeSizeServed(asked, served, why string) string {
	if asked == "" {
		return fmt.Sprintf("serving size %s because %s", served, why)
	}
	return fmt.Sprintf("asked for size %s; serving %s because %s", asked, served, why)
}

// SizeSharedWith is why an app's node is made at the size other apps share
// the camera at, and what gives the camera another size: a node keeps the
// size it was made with, so the camera has that size for as long as one of
// those apps has a node for it.
func SizeSharedWith(apps []string, size string) string {
	listed, them := strings.Join(apps, ", "), "them"
	if len(apps) == 1 {
		them = apps[0]
	}
	return fmt.Sprintf("the camera is shared with %s at %s, and a camera is captured at one size; for another size, remove %s, deploy this app, then deploy %s again",
		listed, size, listed, them)
}

// SizeNotAmong is why a size is not served by a camera whose KeySizes value
// lists sizes.
func SizeNotAmong(sizes []SizeAtRate) string {
	listed := make([]string, len(sizes))
	for i, size := range sizes {
		listed[i] = size.Size()
	}
	if last := len(listed) - 1; last > 0 {
		listed = append(listed[:last-1], listed[last-1]+" or "+listed[last])
	}
	return "a node of this camera can be made at " + strings.Join(listed, ", ")
}

const softwareEncoderSuffix = " (software)"

// SoftwareEncoder is the KeyH264Encoder value for a software element.
func SoftwareEncoder(element string) string { return element + softwareEncoderSuffix }

// SoftwareEncoderOf takes the element out of a KeyH264Encoder value, and
// reports false for a value that does not name a software encoder.
func SoftwareEncoderOf(value string) (element string, ok bool) {
	element, ok = strings.CutSuffix(value, softwareEncoderSuffix)
	return element, ok && element != ""
}

// DescribeEncoderPreset says at which preset a camera's software encoder will
// run for a consumer that states the preset stated, or none (""): the camera
// has one encoder for all its consumers, so what the others state then is not
// known beforehand. fallback is what it runs at when no consumer states one.
func DescribeEncoderPreset(stated, fallback string) string {
	if stated == "" {
		return fmt.Sprintf("at preset %s or the fastest one a consumer of the camera states", fallback)
	}
	return fmt.Sprintf("at preset %s or a faster one another consumer of the camera states", stated)
}

// DescribePresetNotApplied says that a stated preset is not applied, with the
// agent's reason.
func DescribePresetNotApplied(stated, why string) string {
	return fmt.Sprintf("preset %s is not applied: %s", stated, why)
}

// KeyModeOfFormat is the mode of the node an app gets for the camera when its
// entitlement asks for a format other than the default, e.g.
// "share_mode_native". The default format's mode is under KeyMode.
func KeyModeOfFormat(format string) string { return KeyMode + "_" + format }

// KeyUnavailableOfFormat is why a shared camera cannot be declared in a
// format, e.g. "share_unavailable_native". An app that asks for that format
// gets a node of another format instead (appconfig.CameraFormatsServedFor).
func KeyUnavailableOfFormat(format string) string { return KeyUnavailable + "_" + format }
