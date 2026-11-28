package services

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/camerashare"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// nodeFrames is what a capture of a camera has for camera nodes: the camera's
// own frames, whole, and pictures. A camera type that captures differently
// changes what this reports, and no node code.
type nodeFrames struct {
	// refused is why no capture of this camera feeds a node.
	refused string
	// own are the camera's own frames; ownDeclined is why none are handed on.
	// native says a native source captures the camera either way, so its
	// pictures are decoded from its own frames, not tapped from a pipeline.
	own         ownFrames
	ownDeclined string
	native      bool
	// pictures and pictureRate describe its pictures; picturesWhyNot is why
	// it has none.
	pictures       *agentpb.RawFormat
	pictureRate    uint32
	picturesWhyNot string
	// h264Encoder names the element this device makes H.264 with from the
	// camera's own frames; empty for a camera whose own frames need no encoder
	// and for a device that cannot encode them.
	h264Encoder string
}

func (f nodeFrames) softwareEncoder() string { return softwareEncoderAmong(f.h264Encoder) }

// isDepthOrInfraredNode is behind a var so tests can describe a RealSense node
// without sysfs.
var isDepthOrInfraredNode = isRealSenseDepthNode

// notCapturedForNodes is why the agent's capture of a camera has nothing for a
// node, or "": the captures that hand on whole frames or tap pictures are those
// of USB cameras that are not depth, infrared or thermal sensors.
func (s *VideoService) notCapturedForNodes(dev *agentpb.VideoDevice) string {
	switch dev.GetTransport() {
	case agentpb.VideoTransport_VIDEO_TRANSPORT_USB:
	case agentpb.VideoTransport_VIDEO_TRANSPORT_CSI:
		return "CSI cameras are not shared yet"
	default:
		return "only USB cameras are shared in this release"
	}
	if isDepthOrInfraredNode(dev.GetPath()) {
		return "depth and infrared nodes are not shared"
	}
	if dev.GetThermal() != nil {
		return "thermal cameras are not shared; an app reads their measurements at a mode it picks"
	}
	var formats []uint32
	if s.capturePixelFormats != nil {
		formats, _ = s.capturePixelFormats(dev.GetPath())
	}
	if len(formats) == 0 {
		return "the camera's formats could not be read"
	}
	return ""
}

// noSize asks a camera's capture for no size: the capture chooses one.
var noSize = appconfig.CameraSize{}

const ownFramesNotWholeAt = "the camera's own frames are not captured whole at %s: %s"

// A stated size is served up to the size of the largest picture a node
// carries, for every camera and every format.
const statedSizeAboveLimit = "%s is above %dx%d, the largest size a node is made at for a stated size"

func aboveStatedSizeLimit(width, height uint32) bool {
	return width > maxPictureWidth || height > maxPictureHeight
}

// ownFramesAt is what a capture asked for size hands on of the camera's own
// frames, or why it hands on none whole.
func (s *VideoService) ownFramesAt(path string, size appconfig.CameraSize) (own ownFrames, whyNot string) {
	own, declined, native := s.ownFramesFor(path, &agentpb.StreamVideoRequest{Width: size.Width, Height: size.Height})
	if !native || declined != "" {
		return ownFrames{}, fmt.Sprintf(ownFramesNotWholeAt, size, declined)
	}
	return own, ""
}

// whyNotStated is why an entitlement cannot state size for the camera at
// path, or "": a stated size is at most the largest picture a node carries,
// and one the camera lists in the format its own frames are handed on whole
// in.
func (s *VideoService) whyNotStated(path string, size appconfig.CameraSize) string {
	if aboveStatedSizeLimit(size.Width, size.Height) {
		return fmt.Sprintf(statedSizeAboveLimit, size, maxPictureWidth, maxPictureHeight)
	}
	own, whyNot := s.ownFramesAt(path, size)
	if whyNot == "" && !slices.Contains(ownFrameSizes(path, own.codec), [2]uint32{size.Width, size.Height}) {
		whyNot = fmt.Sprintf("the camera lists no %s at %s", compressedNodeFormats[own.codec].name, size)
	}
	return whyNot
}

// ownFrameSizes lists the sizes the camera offers its own frames of codec in.
func ownFrameSizes(path string, codec agentpb.VideoCodec) [][2]uint32 {
	return enumerateRawFrameSizes(path, compressedNodeFormats[codec].v4l2)
}

// listedFrameSizes remembers, for each camera a listing has shown, the sizes
// it lists in a codec up to the stated-size limit and the rate at each. A
// camera's list does not change while it is plugged in, and reading it opens
// the camera's node once and once more for each size, which every listing
// would otherwise do within the budget it shares with its other cameras.
type listedFrameSizes struct {
	mu       sync.Mutex
	byCamera map[string]map[agentpb.VideoCodec][]camerashare.SizeAtRate
}

// listedCameraKey tells a camera from another that a listing may show at its
// path, by what the listing says of it.
func listedCameraKey(dev *agentpb.VideoDevice) string {
	return dev.GetPath() + "\x00" + dev.GetStableId() + "\x00" + dev.GetName()
}

// of lists the sizes dev offers its own frames of codec in, smallest first.
func (l *listedFrameSizes) of(dev *agentpb.VideoDevice, codec agentpb.VideoCodec) []camerashare.SizeAtRate {
	key := listedCameraKey(dev)
	l.mu.Lock()
	sizes, read := l.byCamera[key][codec]
	l.mu.Unlock()
	if read {
		return sizes
	}
	format := compressedNodeFormats[codec].v4l2
	for _, listed := range ownFrameSizes(dev.GetPath(), codec) {
		if listed[0] == 0 || listed[1] == 0 || aboveStatedSizeLimit(listed[0], listed[1]) {
			continue
		}
		size := camerashare.SizeAtRate{Width: listed[0], Height: listed[1], FPS: highestFrameRateFor(dev.GetPath(), format, listed[0], listed[1])}
		if size.FPS == 0 {
			size.FPS = defaultSharedFPS
		}
		if !slices.Contains(sizes, size) {
			sizes = append(sizes, size)
		}
	}
	slices.SortFunc(sizes, func(a, b camerashare.SizeAtRate) int {
		return cmp.Or(cmp.Compare(uint64(a.Width)*uint64(a.Height), uint64(b.Width)*uint64(b.Height)), cmp.Compare(a.Width, b.Width))
	})
	l.mu.Lock()
	if l.byCamera == nil {
		l.byCamera = make(map[string]map[agentpb.VideoCodec][]camerashare.SizeAtRate)
	}
	if l.byCamera[key] == nil {
		l.byCamera[key] = make(map[agentpb.VideoCodec][]camerashare.SizeAtRate)
	}
	l.byCamera[key][codec] = sizes
	l.mu.Unlock()
	return sizes
}

// keepOnly forgets every camera a listing no longer shows.
func (l *listedFrameSizes) keepOnly(listed []*agentpb.VideoDevice) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key := range l.byCamera {
		if !slices.ContainsFunc(listed, func(dev *agentpb.VideoDevice) bool { return listedCameraKey(dev) == key }) {
			delete(l.byCamera, key)
		}
	}
}

// statedSizeCodecs are the codecs a camera's own frames are handed on whole
// in, in the order their capture sources are asked.
var statedSizeCodecs = []agentpb.VideoCodec{agentpb.VideoCodec_VIDEO_CODEC_H264, videoCodecMJPEG}

// statableSizes lists the sizes an entitlement can state for the camera's
// node, smallest first, each with the rate its capture runs at there, or says
// why none can be stated. They are the sizes whyNotStated passes: those the
// camera lists, up to the limit, in the codec its own frames are handed on
// whole in. chosen is what the capture has for nodes at the size it chooses.
func (s *VideoService) statableSizes(dev *agentpb.VideoDevice, chosen nodeFrames) (sizes []camerashare.SizeAtRate, whyNone string) {
	if chosen.refused != "" {
		return nil, chosen.refused
	}
	codec, whole := chosen.own.codec, chosen.native && chosen.ownDeclined == ""
	if !whole {
		codec, whole = s.codecWholeAtAListedSize(dev)
	}
	if !whole {
		return nil, fmt.Sprintf(ownFramesNotWhole, chosen.ownDeclined)
	}
	if sizes = s.sizesListed.of(dev, codec); len(sizes) == 0 {
		return nil, fmt.Sprintf("the camera lists no %s size up to %dx%d", compressedNodeFormats[codec].name, maxPictureWidth, maxPictureHeight)
	}
	return sizes, ""
}

// codecWholeAtAListedSize is for a camera whose own frames are not handed on
// whole at the size a capture chooses: they can be at another one, as with a
// camera that has JPEG only below that size. What decides whether a source
// hands frames on whole, apart from the size being listed and within the
// limit, does not depend on the size, so the smallest size the camera lists in
// a codec answers for all of them.
func (s *VideoService) codecWholeAtAListedSize(dev *agentpb.VideoDevice) (codec agentpb.VideoCodec, whole bool) {
	for _, codec := range statedSizeCodecs {
		sizes := s.sizesListed.of(dev, codec)
		if len(sizes) == 0 {
			continue
		}
		smallest := appconfig.CameraSize{Width: sizes[0].Width, Height: sizes[0].Height}
		if own, whyNot := s.ownFramesAt(dev.GetPath(), smallest); whyNot == "" && own.codec == codec {
			return codec, true
		}
	}
	return 0, false
}

// framesForNodes asks the capture sources what a camera captured at size, or
// at the size its capture chooses for noSize, has for nodes. It captures
// nothing.
func (s *VideoService) framesForNodes(dev *agentpb.VideoDevice, size appconfig.CameraSize) nodeFrames {
	if refused := s.notCapturedForNodes(dev); refused != "" {
		return nodeFrames{refused: refused}
	}
	gstPath, available, err := s.gstElements()
	if err != nil {
		return nodeFrames{refused: "GStreamer is not installed on this device"}
	}
	var frames nodeFrames
	asked := &agentpb.StreamVideoRequest{Width: size.Width, Height: size.Height}
	frames.own, frames.ownDeclined, frames.native = s.ownFramesFor(dev.GetPath(), asked)
	switch {
	case !frames.native:
		frames.pictures, frames.pictureRate, frames.picturesWhyNot = tappedPictures(dev.GetPath(), asked, gstPath, available)
	case frames.ownDeclined == "":
		// The layer that decodes the pictures has chosen the encoder too. A
		// camera with no pictures has no layer to ask.
		if layer, whyNot := s.pictureLayerFor(nil, dev.GetPath(), frames.own); layer != nil {
			frames.pictures, frames.h264Encoder = layer.pictures, layer.h264Encoder()
		} else {
			frames.picturesWhyNot, frames.h264Encoder = whyNot, h264EncoderFrom(frames.own.codec, available)
		}
		frames.pictureRate = frames.own.framerate
	}
	return frames
}

// decodedPictures are the pictures the derived layer makes from a natively
// captured camera's frames, or why it makes none.
func (s *VideoService) decodedPictures(path string, own ownFrames) (pictures *agentpb.RawFormat, whyNot string) {
	layer, whyNot := s.pictureLayerFor(nil, path, own)
	if layer == nil {
		return nil, whyNot
	}
	return layer.pictures, ""
}

// tappedPictures are the pictures a pipeline capture of a camera for asked
// tees to its tap, and the rate it captures at, or why it has none.
func tappedPictures(path string, asked *agentpb.StreamVideoRequest, gstPath string, available map[string]bool) (pictures *agentpb.RawFormat, rate uint32, whyNot string) {
	plan, err := planGStreamerPipelineShaped(pipelineShape{encode: false}, gstPath, path,
		asked, "", false, camera.TransportUSB, "", pipeWireSource{}, available)
	if err != nil && !errors.Is(err, errNoTapOnlyPipeline) {
		return nil, 0, "no shared mode: " + err.Error()
	}
	if plan.pixels == nil {
		return nil, 0, "no shared mode: " + plan.rawReason()
	}
	captureFormat := uint32(v4l2PixFmtMJPEG)
	if plan.raw != nil {
		for _, f := range rawPixelFormats {
			if f.fourcc == plan.raw.GetFourcc() {
				captureFormat = f.v4l2
			}
		}
	}
	return plan.pixels, highestFrameRateFor(path, captureFormat, plan.pixels.GetWidth(), plan.pixels.GetHeight()), ""
}

const (
	ownFramesNotWhole     = "the camera's own frames are not captured whole: %s"
	ownFramesNotDescribed = "the camera's own frames cannot be declared before they are captured: %s"
)

// nodeCodec is the codec of the frames a compressed node of format carries from
// this camera: its own, or the H.264 made from them.
func (f nodeFrames) nodeCodec(format string) agentpb.VideoCodec {
	if fixed, ok := shareFormatCodecs[format]; ok {
		return fixed
	}
	return f.own.codec
}

// whyNo is why the camera has no frames for a node of format, or "".
func (f nodeFrames) whyNo(format string) string {
	pictures := formatCarriesPictures(format)
	switch {
	case f.refused != "":
		return f.refused
	case f.native && f.ownDeclined != "":
		return fmt.Sprintf(ownFramesNotDescribed, f.ownDeclined)
	case pictures && f.pictures == nil:
		return f.picturesWhyNot
	case !pictures && f.ownDeclined != "":
		return fmt.Sprintf(ownFramesNotWhole, f.ownDeclined)
	}
	return ""
}
