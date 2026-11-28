package services

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/camerashare"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// sharedMode is the one format an app's agent-fed camera node declares. It
// always comes from shareDecisionFor, so the node declares exactly what the
// hub subscription of its Format delivers.
type sharedMode struct {
	Width, Height uint32
	Fourcc        string
	BytesPerLine  uint32
	FPS           uint32
	// Format is the entitlement format the node serves (appconfig.CameraFormats).
	Format string
	// MaxFrameBytes is the largest frame of a compressed mode: the size asked
	// of the node, and once a node has taken the mode, the size its kernel
	// gave. Zero for a picture mode, whose frames are all frameBytes long.
	MaxFrameBytes uint32
}

// asksWhat reports whether a node opened in other would be asked for what m
// asks: the same mode, whatever maximum frame size a kernel gave either.
func (m sharedMode) asksWhat(other sharedMode) bool {
	m.MaxFrameBytes, other.MaxFrameBytes = min(m.MaxFrameBytes, 1), min(other.MaxFrameBytes, 1)
	return m == other
}

// String reads "1280x720 YUYV, 30 fps"; the fourcc is trimmed ("Y16 " -> "Y16").
func (m sharedMode) String() string {
	return camerashare.Mode{Width: m.Width, Height: m.Height, Fourcc: m.Fourcc, FPS: m.FPS}.String()
}

func describeShareNode(mode sharedMode, stamp string) string {
	return fmt.Sprintf("%s, %s", mode, describeShareSettings(mode.Format, stamp))
}

func describeShareSettings(format, stamp string) string {
	return fmt.Sprintf("format %s, stamp %s", format, stamp)
}

// describeStatedSize names the size of a node whose camera is captured at a
// size an entitlement states.
func describeStatedSize(mode sharedMode, sized bool) string {
	if !sized {
		return ""
	}
	return ", size " + mode.size().String()
}

func describeStatedPreset(preset appconfig.EncodePreset) string {
	if preset == noPreset {
		return ""
	}
	return ", preset " + preset.String()
}

func (m sharedMode) frameBytes() int { return int(m.BytesPerLine) * int(m.Height) }

func (m sharedMode) size() appconfig.CameraSize {
	return appconfig.CameraSize{Width: m.Width, Height: m.Height}
}

func (m sharedMode) compressed() bool { return m.MaxFrameBytes > 0 }

// formatCarriesPictures reports whether a node of this entitlement format
// carries decoded pictures, each exactly one frame size long.
func formatCarriesPictures(format string) bool { return format == appconfig.CameraFormatPixels }

func (m sharedMode) bufferBytes() int {
	if m.compressed() {
		return int(m.MaxFrameBytes)
	}
	return m.frameBytes()
}

type compressedNodeFormat struct {
	v4l2 uint32
	name string
}

var compressedNodeFormats = map[agentpb.VideoCodec]compressedNodeFormat{
	videoCodecMJPEG:                     {v4l2PixFmtMJPEG, "JPEG"},
	agentpb.VideoCodec_VIDEO_CODEC_H264: {v4l2PixFmtH264, "H.264"},
}

// pixelFormat is the V4L2 pixel format of the mode's fourcc, or 0 for a fourcc
// no node can declare.
func (m sharedMode) pixelFormat() uint32 {
	if m.compressed() {
		for _, f := range compressedNodeFormats {
			if fourccName(f.v4l2) == m.Fourcc {
				return f.v4l2
			}
		}
		return 0
	}
	for _, f := range rawPixelFormats {
		if f.fourcc == m.Fourcc {
			return f.v4l2
		}
	}
	return 0
}

func compressedMode(codec agentpb.VideoCodec, format string, width, height, fps uint32) sharedMode {
	return sharedMode{
		Width: width, Height: height, Fourcc: fourccName(compressedNodeFormats[codec].v4l2), FPS: fps,
		Format: format, MaxFrameBytes: maxFrameBytes,
	}
}

// carries reports whether f is a frame a node in this mode declares: a picture
// in exactly its layout, or a compressed frame of its codec.
func (m sharedMode) carries(f *videoFrame) bool {
	if rf := f.rawFmt; rf != nil {
		return rf.GetWidth() == m.Width && rf.GetHeight() == m.Height &&
			strings.TrimSpace(rf.GetFourcc()) == strings.TrimSpace(m.Fourcc) &&
			rf.GetBytesPerLine() == m.BytesPerLine
	}
	declared, known := compressedNodeFormats[f.codec]
	return m.compressed() && known && fourccName(declared.v4l2) == m.Fourcc
}

func describeNodeFrame(f *videoFrame) string {
	if f.rawFmt != nil {
		return describeRawFormat(f.rawFmt)
	}
	if declared, known := compressedNodeFormats[f.codec]; known {
		return declared.name
	}
	return strings.TrimPrefix(f.codec.String(), "VIDEO_CODEC_")
}

// admits reports whether a stream request is satisfied by this mode: every
// width, height and framerate the request names equals the mode's.
func (m sharedMode) admits(req *agentpb.StreamVideoRequest) bool {
	if w := req.GetWidth(); w != 0 && w != m.Width {
		return false
	}
	if h := req.GetHeight(); h != 0 && h != m.Height {
		return false
	}
	if f := req.GetFramerate(); f != 0 && f != m.FPS {
		return false
	}
	return true
}

// shareDecision says whether a camera is shared and, when it is, at what mode;
// otherwise Reason says why not. AskedFormat is set when the node serves
// another format than the app asked for, because the camera cannot be declared
// in that one, and AskedWhyNot says why it cannot. SoftwareEncoder names the
// software element that makes the node's frames on this device, and is empty
// for a node that carries what the camera produces, for pictures, and for an
// encoder not known to be software. PresetIgnored is why a preset stated for
// an h264 node is not applied, and is empty for an h264 node whose encoder
// takes one and for a node of another format. Sized says the camera is
// captured at Mode's size because an app's entitlement states it, where a
// capture that names no size chooses another. SizeWhy is why the node is made
// at a size that is neither the one its app states nor the default one, and
// AskedSize is the size the app states then, if it states one.
type shareDecision struct {
	Shared                   bool
	Mode                     sharedMode
	Reason                   string
	AskedFormat, AskedWhyNot string
	SoftwareEncoder          string
	PresetIgnored            string
	Sized                    bool
	AskedSize                appconfig.CameraSize
	SizeWhy                  string
}

// describePresetWhenRead says at which preset an encoder that takes one will
// run for a consumer that states stated, or none, in the words the command
// line uses too. It is "" for an encoder that takes no preset.
func describePresetWhenRead(element string, stated appconfig.EncodePreset) string {
	fallback := encoderPreset(element, noPreset)
	if fallback == noPreset {
		return ""
	}
	return camerashare.DescribeEncoderPreset(stated.String(), fallback.String())
}

func betweenCommas(clause string) string {
	if clause == "" {
		return ""
	}
	return ", " + clause + ","
}

// describeSoftwareEncoder is what a node in this phase says of the software
// element that makes its frames: that it feeds the node while the app reads,
// at the preset it runs at, and that it will once the app does, at the preset
// the app's statement leaves it. In every other phase nothing feeds it.
func describeSoftwareEncoder(element string, phase sharePhase, stated, running appconfig.EncodePreset) string {
	fed := "fed by the software encoder " + element
	switch phase {
	case shareReading:
		if running != noPreset {
			fed += " at preset " + running.String()
		}
		return fed
	case shareIdle:
		fed += " when the app reads"
		if when := describePresetWhenRead(element, stated); when != "" {
			fed += ", " + when
		}
		return fed
	}
	return ""
}

// describePresetNotRunning is what a node that is read says when its app
// stated a preset and the camera's encoder runs at another.
func describePresetNotRunning(stated, running appconfig.EncodePreset) string {
	if stated == noPreset || running == noPreset || stated == running {
		return ""
	}
	return fmt.Sprintf("asked for preset %s; the camera's one encoder serves all its consumers and runs at %s", stated, running)
}

func describePresetIgnored(stated appconfig.EncodePreset, why string) string {
	if stated == noPreset || why == "" {
		return ""
	}
	return camerashare.DescribePresetNotApplied(stated.String(), why)
}

// Why a preset stated for an h264 node or for a campaign's stored video is
// not applied.
const (
	presetIgnoredOwnH264   = "the camera produces H.264 itself, so nothing is encoded"
	presetIgnoredByEncoder = "this device encodes with %s, which takes no preset"
	presetIgnoredNoEncoder = "no H.264 encoder that takes one was found on this device"
	presetIgnoredUnshaped  = "this camera's pipeline always runs its encoder at the default preset, %s"
)

func describeServedInstead(askedFormat, servedFormat, whyNot string) string {
	return fmt.Sprintf("asked for %s; serving %s because %s", askedFormat, servedFormat, whyNot)
}

// defaultSharedFPS is the rate declared when the camera advertises none.
const defaultSharedFPS = 30

// shareDecisionFor decides whether the camera dev is served to an app that
// asks for format through an agent-fed node, and at which mode. An app gets a
// node for every camera that can have one: a camera that cannot be declared in
// the format asked for is served in the first format it can be declared in
// (appconfig.CameraFormatsServedFor). A camera with no mode at all gives the
// reason it has no pictures.
func (s *VideoService) shareDecisionFor(_ context.Context, dev *agentpb.VideoDevice, format string) shareDecision {
	return s.shareDecisionAt(dev, noSize, format)
}

// shareDecisionAt is shareDecisionFor with the camera captured at size, or at
// the size its capture chooses for noSize.
func (s *VideoService) shareDecisionAt(dev *agentpb.VideoDevice, size appconfig.CameraSize, format string) shareDecision {
	candidates := appconfig.CameraFormatsServedFor(format)
	decisions := s.shareDecisionsAt(dev, size, candidates...)
	for _, served := range candidates {
		decision := decisions[served]
		if !decision.Shared {
			continue
		}
		if served != format {
			decision.AskedFormat, decision.AskedWhyNot = format, decisions[format].Reason
		}
		return decision
	}
	return decisions[appconfig.CameraFormatPixels]
}

// shareDecisionsFor decides each format on its own, with no other format
// served instead. What the camera has for a node is the capture's to say
// (framesForNodes); this only declares a mode for it.
func (s *VideoService) shareDecisionsFor(dev *agentpb.VideoDevice, formats ...string) map[string]shareDecision {
	return s.shareDecisionsAt(dev, noSize, formats...)
}

func (s *VideoService) shareDecisionsAt(dev *agentpb.VideoDevice, size appconfig.CameraSize, formats ...string) map[string]shareDecision {
	decisions, _ := s.shareDecisionsFromFramesAt(dev, size, formats...)
	return decisions
}

// shareDecisionsFromFramesAt is shareDecisionsAt with what the capture said it
// has for nodes, for a caller that has more to ask of it; asked is false on a
// device where nothing was asked because no node can be made.
func (s *VideoService) shareDecisionsFromFramesAt(dev *agentpb.VideoDevice, size appconfig.CameraSize, formats ...string) (decisions map[string]shareDecision, frames *nodeFrames) {
	decisions = make(map[string]shareDecision, len(formats))
	if s.loopback == nil || s.loopback.Available() != nil {
		for _, format := range formats {
			decisions[format] = shareDecision{Reason: "no compatible v4l2loopback module on this device"}
		}
		return decisions, nil
	}
	asked := s.framesForNodes(dev, size)
	frames = &asked
	for _, format := range formats {
		decision := shareDecisionOf(asked, format).namingSoftwareEncoderOf(asked).sayingWhyAPresetIsIgnoredOf(asked)
		decision.Sized = decision.Shared && size != noSize
		decisions[format] = decision
	}
	return decisions, frames
}

// sizeNotCapturedNow is why a node made while other containers hold the
// camera at a stated size has the size a capture chooses all the same.
const sizeNotCapturedNow = "the camera is shared with %s at %s and is not captured at that size now: %s"

// shareDecisionStating is shareDecisionFor for an app whose entitlement
// states a size for the camera's node, or none. A camera is captured at one
// size: while other containers share it, held is how, and the node is made
// at that size whatever the app states. Otherwise a stated size the camera
// is captured at is the node's. A size never costs the app its node: where
// the camera is not captured at it, the node has the size a capture chooses.
func (s *VideoService) shareDecisionStating(dev *agentpb.VideoDevice, format string, stated appconfig.CameraSize, held *sharedCapture) shareDecision {
	if held != nil {
		at := held.mode.size()
		decision := s.shareDecisionAt(dev, held.size(), format)
		switch {
		case !decision.Shared && held.sized:
			chosen := s.shareDecisionAt(dev, noSize, format)
			if chosen.Shared {
				chosen.SizeWhy = fmt.Sprintf(sizeNotCapturedNow, strings.Join(held.apps, ", "), at, decision.Reason)
				if stated != chosen.Mode.size() {
					chosen.AskedSize = stated
				}
			}
			return chosen
		case !decision.Shared:
		case stated != noSize && stated != at:
			decision.AskedSize, decision.SizeWhy = stated, camerashare.SizeSharedWith(held.apps, at.String())
		case stated == noSize && held.sized:
			decision.SizeWhy = camerashare.SizeSharedWith(held.apps, at.String())
		}
		return decision
	}
	chosen := s.shareDecisionAt(dev, noSize, format)
	if stated == noSize || !chosen.Shared || chosen.Mode.size() == stated {
		return chosen
	}
	whyNot := s.whyNotStated(dev.GetPath(), stated)
	if whyNot == "" {
		sized := s.shareDecisionAt(dev, stated, format)
		if sized.Shared {
			return sized
		}
		whyNot = sized.Reason
	}
	chosen.AskedSize, chosen.SizeWhy = stated, whyNot
	return chosen
}

// namingSoftwareEncoderOf is the decision with the software element that
// makes its node's frames from the camera's own, for a compressed node whose
// codec is not the camera's.
func (d shareDecision) namingSoftwareEncoderOf(frames nodeFrames) shareDecision {
	if d.Shared && d.Mode.compressed() && frames.nodeCodec(d.Mode.Format) != frames.own.codec {
		d.SoftwareEncoder = frames.softwareEncoder()
	}
	return d
}

func (d shareDecision) sayingWhyAPresetIsIgnoredOf(frames nodeFrames) shareDecision {
	if !d.Shared || d.Mode.Format != appconfig.CameraFormatH264 {
		return d
	}
	switch {
	case frames.nodeCodec(d.Mode.Format) == frames.own.codec:
		d.PresetIgnored = presetIgnoredOwnH264
	case frames.h264Encoder == "":
		d.PresetIgnored = presetIgnoredNoEncoder
	case encoderPreset(frames.h264Encoder, noPreset) == noPreset:
		d.PresetIgnored = fmt.Sprintf(presetIgnoredByEncoder, frames.h264Encoder)
	}
	return d
}

func shareDecisionOf(frames nodeFrames, format string) shareDecision {
	if whyNot := frames.whyNo(format); whyNot != "" {
		return shareDecision{Reason: whyNot}
	}
	var mode sharedMode
	if formatCarriesPictures(format) {
		mode = sharedMode{
			Width: frames.pictures.GetWidth(), Height: frames.pictures.GetHeight(), Fourcc: frames.pictures.GetFourcc(),
			BytesPerLine: frames.pictures.GetBytesPerLine(), FPS: frames.pictureRate, Format: format,
		}
	} else {
		mode = compressedMode(frames.nodeCodec(format), format, frames.own.width, frames.own.height, frames.own.framerate)
	}
	if mode.FPS == 0 {
		mode.FPS = defaultSharedFPS
	}
	return shareDecision{Shared: true, Mode: mode}
}

// shareFormatCodecs is the codec of the frames a compressed node format
// carries, for the formats that fix one; a format absent here carries the
// codec of the camera's own frames.
var shareFormatCodecs = map[string]agentpb.VideoCodec{
	appconfig.CameraFormatH264: agentpb.VideoCodec_VIDEO_CODEC_H264,
}

// ownFramesAtDefaults is the camera's own frames as a capture that names no
// parameters hands them on whole, or why it hands on none. native says a
// native source captures the camera either way.
func (s *VideoService) ownFramesAtDefaults(path string) (own ownFrames, declined string, native bool) {
	return s.ownFramesFor(path, s.atSharedSize(path, &agentpb.StreamVideoRequest{}))
}

// Why a node gets no frames from a camera that is captured. Each says what
// the developer can do: a node keeps the mode it was made with, so the way to
// another one is another deploy.
const (
	picturesWithoutFrameNumbers = `the camera's own frames are not captured whole (%s), so its pictures carry no frame number for the "frame" stamp`
	picturesNotMade             = `no pictures are made from this camera's frames (%s); deploy the app again and its node carries the camera's own frames, or set "format": "native" on its camera entitlement`
	nodeModeNotDelivered        = `the camera now delivers %s and the node declares %s; deploy the app again to get a node for what the camera delivers`
	nodeSizeNotCaptured         = `the camera is captured at %s for %s and the node declares %s; deploy the app again to get a node at the size the camera is captured at`
)

// nodeUnservedAt is why a default capture of the camera at path, which is how
// a share runs it, has no frames for a node of this mode and stamp, or "". It
// captures nothing: it asks what the capture sources would hand on now, which
// is not what they listed when the node was made once one of them has refused
// the camera or the pictures decoded from it have been given up.
func (s *VideoService) nodeUnservedAt(path string, mode sharedMode, stamp string) string {
	own, declined, native := s.ownFramesAtDefaults(path)
	switch {
	case declined != "" && mode.compressed():
		return fmt.Sprintf(ownFramesNotWhole, declined)
	case declined != "" && stamp == appconfig.CameraStampFrame:
		return fmt.Sprintf(picturesWithoutFrameNumbers, declined)
	case declined != "" || !native:
		return ""
	case mode.compressed():
		delivered := nodeFrames{own: own}.nodeCodec(mode.Format)
		if fourccName(compressedNodeFormats[delivered].v4l2) != mode.Fourcc {
			return fmt.Sprintf(nodeModeNotDelivered, compressedNodeFormats[delivered].name, mode)
		}
		return ""
	}
	pictures, whyNot := s.decodedPictures(path, own)
	switch {
	case pictures == nil:
		return fmt.Sprintf(picturesNotMade, whyNot)
	case !mode.carries(&videoFrame{rawFmt: pictures}):
		return fmt.Sprintf(nodeModeNotDelivered, describeRawFormat(pictures), mode)
	}
	return ""
}

// gstElementsMemo is a successful gst listing kept for the service's life, and
// the one listing in flight, if any.
type gstElementsMemo struct {
	mu        sync.Mutex
	gstPath   string
	available map[string]bool
	inflight  *gstListing
}

// gstListing is one attempt at listing; callers that arrive meanwhile wait on done.
type gstListing struct {
	done      chan struct{}
	gstPath   string
	available map[string]bool
	err       error
}

// gstDiscover finds gst-launch-1.0 and lists the installed elements. Behind a
// var so tests can count and fail listings.
var gstDiscover = func() (string, map[string]bool, error) {
	launch, err := resolveGSTBinary("gst-launch-1.0")
	if err != nil {
		return "", nil, err
	}
	inspect, err := resolveGSTBinary("gst-inspect-1.0")
	if err != nil {
		return "", nil, err
	}
	elements, err := listGSTElements(inspect)
	if err != nil {
		return "", nil, err
	}
	return launch, elements, nil
}

// gstElements finds gst-launch-1.0 and lists the installed elements, once. The
// returned element map is shared and read-only. Callers that arrive while a
// listing runs wait for its result instead of starting another; a failure is
// shared with those waiting but not remembered, so installing GStreamer later
// works without a restart. The lock is never held across the listing.
func (s *VideoService) gstElements() (gstPath string, available map[string]bool, err error) {
	m := &s.gstMemo
	m.mu.Lock()
	if m.available != nil {
		defer m.mu.Unlock()
		return m.gstPath, m.available, nil
	}
	if l := m.inflight; l != nil {
		m.mu.Unlock()
		<-l.done
		return l.gstPath, l.available, l.err
	}
	l := &gstListing{done: make(chan struct{})}
	m.inflight = l
	m.mu.Unlock()

	l.gstPath, l.available, l.err = gstDiscover()

	m.mu.Lock()
	if l.err == nil {
		m.gstPath, m.available = l.gstPath, l.available
	}
	m.inflight = nil
	m.mu.Unlock()
	close(l.done)
	return l.gstPath, l.available, l.err
}

// v4l2FrmIvalEnum matches struct v4l2_frmivalenum (52 bytes). The union is the
// larger stepwise variant; only the discrete numerator/denominator are read.
type v4l2FrmIvalEnum struct {
	Index       uint32
	PixelFormat uint32
	Width       uint32
	Height      uint32
	Type        uint32
	Numerator   uint32 // discrete.numerator
	Denominator uint32 // discrete.denominator
	_           [4]uint32
	_           [2]uint32
}

var (
	_ [52 - unsafe.Sizeof(v4l2FrmIvalEnum{})]byte
	_ [unsafe.Sizeof(v4l2FrmIvalEnum{}) - 52]byte
	_ [20 - unsafe.Offsetof(v4l2FrmIvalEnum{}.Numerator)]byte
	_ [unsafe.Offsetof(v4l2FrmIvalEnum{}.Numerator) - 20]byte
)

// A shared camera's mode declares this rate and a capture that was asked for
// none runs at it, so the two agree. Zero when the camera advertises no rate.
func highestFrameRateFor(path string, pixfmt, width, height uint32) uint32 {
	var best uint32
	for _, rate := range frameRatesFor(path, pixfmt, width, height) {
		best = max(best, rate)
	}
	return best
}

// vidiocEnumFrameintervals is VIDIOC_ENUM_FRAMEINTERVALS.
const vidiocEnumFrameintervals = 0xC034564B

// v4l2FrmivalTypeDiscrete is V4L2_FRMIVAL_TYPE_DISCRETE.
const v4l2FrmivalTypeDiscrete = 1

// frameRatesFor lists the discrete frame rates (frames per second, rounded) a
// camera advertises for one format and size. Read-only open, so it answers
// while the camera is streaming. Behind a var so tests can describe a camera.
var frameRatesFor = func(path string, pixfmt, width, height uint32) []uint32 {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(fd) //nolint:errcheck
	var rates []uint32
	for index := uint32(0); index < 64; index++ {
		e := v4l2FrmIvalEnum{Index: index, PixelFormat: pixfmt, Width: width, Height: height}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), vidiocEnumFrameintervals,
			uintptr(unsafe.Pointer(&e))); errno != 0 {
			break
		}
		if e.Type != v4l2FrmivalTypeDiscrete || e.Numerator == 0 {
			continue
		}
		rates = append(rates, uint32(math.Round(float64(e.Denominator)/float64(e.Numerator))))
	}
	return rates
}
