package services

// The size of a camera node.
//
// Every app has a size for each camera: the one its entitlement states, when
// it is within 1920x1080 and is served, and otherwise the size a capture that
// names none chooses. A stated size is served when the camera lists it in the
// format the agent captures it in. Pictures and H.264 the agent encodes, which
// the derived layer makes, are also served at a size the camera does not
// list: the camera is then captured at the smallest size it lists that covers
// the stated one, and the layer scales down to exactly the stated size. The
// camera is captured at the largest size its deployed apps need captured. A
// pixels node is at its own app's size, and the derived layer scales the
// decoded pictures down to it when the capture is larger. A node of the
// camera's own frames is at the capture's size, and a node of H.264 the agent
// encodes at the largest size among the apps that asked for H.264, since a
// camera has one encoder.

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/agent/devcover"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/camerashare"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// noSize asks a camera's capture for no size: the capture chooses one.
var noSize = appconfig.CameraSize{}

func (m sharedMode) size() appconfig.CameraSize {
	return appconfig.CameraSize{Width: m.Width, Height: m.Height}
}

// sizeIsLarger reports whether a holds more pixels than b, or as many in a
// wider picture, so that two sizes are always ordered the same way.
func sizeIsLarger(a, b appconfig.CameraSize) bool {
	pa, pb := uint64(a.Width)*uint64(a.Height), uint64(b.Width)*uint64(b.Height)
	return pa > pb || (pa == pb && a.Width > b.Width)
}

func largerSize(a, b appconfig.CameraSize) appconfig.CameraSize {
	if sizeIsLarger(b, a) {
		return b
	}
	return a
}

func pictureSizeOf(format *agentpb.RawFormat) appconfig.CameraSize {
	return appconfig.CameraSize{Width: format.GetWidth(), Height: format.GetHeight()}
}

// pictureSizes is a set of sizes written "640x480,1280x720", smallest first,
// so that two pipeline shapes with the same sizes compare equal.
type pictureSizes string

func pictureSizesOf(sizes []appconfig.CameraSize) pictureSizes {
	sizes = slices.Clone(sizes)
	sort.Slice(sizes, func(i, j int) bool { return sizeIsLarger(sizes[j], sizes[i]) })
	names := make([]string, 0, len(sizes))
	for _, size := range slices.Compact(sizes) {
		names = append(names, size.String())
	}
	return pictureSizes(strings.Join(names, ","))
}

func (p pictureSizes) list() []appconfig.CameraSize {
	var sizes []appconfig.CameraSize
	for _, name := range strings.Split(string(p), ",") {
		if size, ok := appconfig.ParseCameraSize(name); ok {
			sizes = append(sizes, size)
		}
	}
	return sizes
}

// holds reports whether every size of other is one of p's.
func (p pictureSizes) holds(other pictureSizes) bool {
	mine := p.list()
	for _, size := range other.list() {
		if !slices.Contains(mine, size) {
			return false
		}
	}
	return true
}

// sizeDemand is the part of a hub a derived layer reads for the sizes its
// subscribers state, and tells the size its encoder runs at. Reached by type
// assertion on the demand, like pixelSink on a sink.
type sizeDemand interface {
	// statedEncodeSize is the largest size the subscribers to encoded frames
	// state, or the explicit capture size if no node requested a scale.
	statedEncodeSize() appconfig.CameraSize
	// statedPictureSizes is the size each subscriber to pictures states, and
	// noSize for one that states none.
	statedPictureSizes() []appconfig.CameraSize
	setEncoderSize(appconfig.CameraSize, bool)
}

var _ sizeDemand = (*deviceHub)(nil)

func (h *deviceHub) statedEncodeSize() appconfig.CameraSize {
	h.mu.Lock()
	defer h.mu.Unlock()
	stated := noSize
	for _, sub := range h.subs {
		if sub.kind == encodedFrames && !sub.closed {
			stated = largerSize(stated, sub.size)
		}
	}
	// Native JPEG passes the resolved dimensions to the derived layer.
	// Keep the size requested by a viewer or a shared capture.
	if stated == noSize && h.width != 0 && h.height != 0 {
		return appconfig.CameraSize{Width: h.width, Height: h.height}
	}
	return stated
}

func (h *deviceHub) statedPictureSizes() []appconfig.CameraSize {
	h.mu.Lock()
	defer h.mu.Unlock()
	var sizes []appconfig.CameraSize
	for _, sub := range h.subs {
		if sub.kind.readsTap() && !sub.closed {
			sizes = append(sizes, sub.size)
		}
	}
	return sizes
}

func (h *deviceHub) setEncoderSize(size appconfig.CameraSize, v4l2 bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.demand.encodeSize = size
	h.demand.v4l2Encoder = v4l2
}

// takes reports whether a subscriber that states size is handed frame. A
// picture scaled down from the capture goes only to the subscribers that
// state its size, and a subscriber that states a size gets pictures of no
// other; every other frame goes to whoever's kind receives it.
func (sub *hubSubscriber) takes(frame *videoFrame) bool {
	if frame.rawFmt == nil || (sub.size == noSize && !frame.scaled) {
		return true
	}
	return sub.size == pictureSizeOf(frame.rawFmt)
}

// A node carries a picture of at most maxPictureBytes, which is the bound an
// entitlement's size is held to.
const _ = uint(maxPictureWidth-camerashare.MaxNodeWidth) + uint(maxPictureHeight-camerashare.MaxNodeHeight)

const (
	sizeNotListed       = "the camera lists no %s at %s"
	sizeNotCovered      = "the camera lists no %s at %s, and none larger within %dx%d to scale pictures down from"
	ownFramesNotWholeAt = "the camera's own frames are not captured whole at %s: %s"
)

// ownFramesAt is what a capture asked for size hands on of the camera's own
// frames, or why it hands on none whole. Only a capture that does serves a
// size an entitlement states.
func (s *VideoService) ownFramesAt(path string, size appconfig.CameraSize) (own ownFrames, whyNot string) {
	own, declined, native := s.ownFramesFor(path, &agentpb.StreamVideoRequest{Width: size.Width, Height: size.Height})
	if !native || declined != "" {
		return ownFrames{}, fmt.Sprintf(ownFramesNotWholeAt, size, declined)
	}
	return own, ""
}

// sizeNotServed is why the camera is not captured at a size an entitlement
// states, or "". The format is the one the agent captures the camera in, and
// nothing here asks which camera it is.
func (s *VideoService) sizeNotServed(path string, size appconfig.CameraSize) string {
	if size.Width > camerashare.MaxNodeWidth || size.Height > camerashare.MaxNodeHeight {
		return camerashare.SizeAboveLimit
	}
	own, whyNot := s.ownFramesAt(path, size)
	if whyNot != "" {
		return whyNot
	}
	if !slices.Contains(s.listedSizesOf(path, own.codec), [2]uint32{size.Width, size.Height}) {
		return fmt.Sprintf(sizeNotListed, compressedNodeFormats[own.codec].name, size)
	}
	return ""
}

// listedSizesOf are the sizes the camera at path lists in the format of its
// own frames: what its node lists, or, for a camera whose frames come from
// elsewhere than its node, the size its capture source says it sends.
func (s *VideoService) listedSizesOf(path string, codec agentpb.VideoCodec) [][2]uint32 {
	if !s.capturedOffNode(path) {
		return enumerateRawFrameSizes(path, compressedNodeFormats[codec].v4l2)
	}
	own, declined, _ := s.ownFramesAtDefaults(path)
	if declined != "" {
		return nil
	}
	return [][2]uint32{{own.width, own.height}}
}

// listedCaptureSizes are the sizes the camera lists in the format the agent
// captures it in, for a camera whose own frames a capture hands on whole, and
// the name of that format. Only such a camera has a derived layer to scale
// its pictures.
func (s *VideoService) listedCaptureSizes(path string) (listed [][2]uint32, format string) {
	own, declined, native := s.ownFramesAtDefaults(path)
	if !native || declined != "" {
		return nil, ""
	}
	return s.listedSizesOf(path, own.codec), compressedNodeFormats[own.codec].name
}

// captureCovering is the size the camera is captured at for pictures of a
// size it does not list (camerashare.CoveringSize), among the sizes a capture
// serves. It is noSize when none covers the size, and whyNot then says so for
// a camera whose pictures the derived layer makes.
func (s *VideoService) captureCovering(path string, size appconfig.CameraSize) (cover appconfig.CameraSize, whyNot string) {
	listed, format := s.listedCaptureSizes(path)
	if format == "" {
		return noSize, ""
	}
	listed = slices.Clone(listed)
	for {
		w, h, ok := camerashare.CoveringSize(listed, size.Width, size.Height)
		if !ok {
			return noSize, fmt.Sprintf(sizeNotCovered, format, size, camerashare.MaxNodeWidth, camerashare.MaxNodeHeight)
		}
		if cover = (appconfig.CameraSize{Width: w, Height: h}); s.sizeNotServed(path, cover) == "" {
			return cover, ""
		}
		listed = slices.DeleteFunc(listed, func(m [2]uint32) bool { return m == [2]uint32{w, h} })
	}
}

// sizesInUse are the sizes of the apps deployed on one camera: the largest
// any of them needs captured, which the camera is captured at, and the
// largest among the apps whose node carries H.264 the agent encodes. Either
// is noSize with no such app.
type sizesInUse struct{ capture, encoded appconfig.CameraSize }

func (u sizesInUse) with(captured, size appconfig.CameraSize, encoded bool) sizesInUse {
	u.capture = largerSize(u.capture, captured)
	if encoded {
		u.encoded = largerSize(u.encoded, size)
	}
	return u
}

// appSize is the size the record's app has for the camera: the one its
// entitlement states, or the default one. It is never read off the node,
// whose size follows the camera's other apps: a record whose state file wrote
// no size is given its node's when it is loaded (loadCameraShares), where the
// two are the same, and the fallback here is for a record made without one.
func (r *shareRecord) appSize() appconfig.CameraSize {
	if r.size == noSize {
		return r.mode.size()
	}
	return r.size
}

// captureSize is the size the record's app needs the camera captured at: its
// own, or the listed size its own is scaled down from.
func (r *shareRecord) captureSize() appconfig.CameraSize {
	if r.needs == noSize {
		return r.appSize()
	}
	return r.needs
}

// sizesInUseLocked counts the records of the camera at path of every
// container but except. Callers hold s.shares.mu.
func (s *VideoService) sizesInUseLocked(path, except string) (inUse sizesInUse) {
	for id, c := range s.shares.containers {
		if c == nil || id == except {
			continue
		}
		for _, r := range c.shares {
			if r != nil && r.cameraPath == path && !r.cameraAbsent && !r.retired {
				inUse = inUse.with(r.captureSize(), r.appSize(), r.encoded)
			}
		}
	}
	return inUse
}

func (s *VideoService) sizesInUse(path, except string) sizesInUse {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	return s.sizesInUseLocked(path, except)
}

// shareDecisionSized is shareDecisionFor for an app whose entitlement states
// a size for the camera's node, or none, on a camera whose other apps have
// the sizes in others. A stated size the camera does not list is served to a
// node of pictures or of H.264 the agent encodes by capturing the camera at
// the listed size that covers it (captureCovering). A stated size that is not
// served leaves the app at the size a capture chooses, and the decision says
// what was asked and why: no node is refused for its size.
func (s *VideoService) shareDecisionSized(dev *agentpb.VideoDevice, format string, stated appconfig.CameraSize, others sizesInUse) shareDecision {
	chosen := s.shareDecisionAt(dev, noSize, format)
	if !chosen.Shared {
		return chosen
	}
	chosen.Default = chosen.Mode.size()
	chosen.Size, chosen.Capture = chosen.Default, largerSize(chosen.Default, others.capture)
	own, needs := chosen.Default, chosen.Default
	var asked appconfig.CameraSize
	var whyNot string
	if stated != noSize && stated != own {
		whyNot = s.sizeNotServed(dev.GetPath(), stated)
		derived := formatCarriesPictures(chosen.Mode.Format) || s.encodesNodeOf(dev, chosen.Mode)
		switch {
		case whyNot == "":
			own, needs = stated, stated
		case derived && whyNot != camerashare.SizeAboveLimit:
			cover, whyNoCover := s.captureCovering(dev.GetPath(), stated)
			if cover != noSize {
				own, needs, whyNot = stated, cover, ""
				break
			}
			if whyNoCover != "" {
				whyNot = whyNoCover
			}
			asked = stated
		default:
			asked = stated
		}
	}
	decision := chosen
	capture := largerSize(needs, others.capture)
	if capture != chosen.Default {
		if decision = s.shareDecisionAt(dev, capture, format); !decision.Shared {
			// Nothing of this format at that size: the node is as a capture
			// that names no size has it.
			chosen.AskedSize, chosen.AskedSizeWhyNot = stated, decision.Reason
			return chosen
		}
	}
	decision.Default, decision.Size, decision.Capture = chosen.Default, own, capture
	if needs != own {
		decision.Needs = needs
	}
	decision.AskedSize, decision.AskedSizeWhyNot = asked, whyNot
	decision.Encoded = s.encodesNodeOf(dev, decision.Mode)
	switch {
	case formatCarriesPictures(decision.Mode.Format):
		decision.Mode = decision.Mode.at(own)
	case decision.Encoded:
		decision.Mode = decision.Mode.at(largerSize(own, others.encoded))
	}
	return decision
}

// encodesNodeOf reports whether a node of mode carries frames the agent
// encodes from the camera's own, which one encoder makes for every such node
// of the camera.
func (s *VideoService) encodesNodeOf(dev *agentpb.VideoDevice, mode sharedMode) bool {
	if !mode.compressed() {
		return false
	}
	own, declined, native := s.ownFramesAtDefaults(dev.GetPath())
	return native && declined == "" && nodeFrames{own: own}.nodeCodec(mode.Format) != own.codec
}

// at is the mode of a node of the same format at another size.
func (m sharedMode) at(size appconfig.CameraSize) sharedMode {
	if m.Width != 0 {
		m.BytesPerLine = m.BytesPerLine / m.Width * size.Width
	}
	m.Width, m.Height = size.Width, size.Height
	return m
}

// describeAppSize names the size of an app whose entitlement states one that
// is served, in the camera's share state and the log.
func describeAppSize(size appconfig.CameraSize, sized bool) string {
	if !sized {
		return ""
	}
	return camerashare.DescribeSize(size.String())
}

// describeNodeSize says how a node's size comes of its app's, or "": pictures
// scaled down from the listed size the camera is captured at for a size it
// does not list (needs, noSize for an app whose own size is captured),
// pictures scaled down from a larger capture, and a node larger than its
// app's size because another app asked for more.
func describeNodeSize(mode sharedMode, app, needs, capture appconfig.CameraSize) string {
	switch {
	case formatCarriesPictures(mode.Format) && needs != noSize && capture == needs && sizeIsLarger(capture, mode.size()):
		return camerashare.DescribeScaledToSize(capture.String(), mode.size().String())
	case formatCarriesPictures(mode.Format) && capture != noSize && sizeIsLarger(capture, mode.size()):
		return camerashare.DescribeScaledDown(capture.String())
	case !formatCarriesPictures(mode.Format) && sizeIsLarger(mode.size(), app):
		return camerashare.DescribeLargerNode(mode.size().String(), app.String())
	}
	return ""
}

// sharedCapture is how the camera at a path is captured for the containers
// that share it: at mode's size and rate, and sized when that size is one an
// entitlement states, where a capture that names no size chooses another.
type sharedCapture struct {
	mode  sharedMode
	sized bool
	apps  []string
}

// size is the size the camera's capture is asked for.
func (c sharedCapture) size() appconfig.CameraSize {
	if !c.sized {
		return noSize
	}
	return c.mode.size()
}

// runs reports whether a hub's producer captures the camera as c says:
// started at the stated size, or, for a camera no app states a size for,
// whatever the hub's request named, the shared mode admits, exactly as
// applySharedMode admits a viewer's.
func (c sharedCapture) runs(h *deviceHub) bool {
	if c.sized && (h.width != c.mode.Width || h.height != c.mode.Height) {
		return false
	}
	return c.mode.admits(&agentpb.StreamVideoRequest{Width: h.width, Height: h.height, Framerate: h.framerate})
}

// startRequest is the request the camera's capture is started with for req:
// req itself, unless it names no size or rate and the camera is shared at a
// size an entitlement states, which is then the size.
func (c sharedCapture) startRequest(req *agentpb.StreamVideoRequest) *agentpb.StreamVideoRequest {
	if !c.sized || !requestsDeviceDefault(req) {
		return req
	}
	out := &agentpb.StreamVideoRequest{}
	if req != nil {
		out = proto.Clone(req).(*agentpb.StreamVideoRequest)
	}
	out.Width, out.Height = c.mode.Width, c.mode.Height
	return out
}

// sharedCaptureOf is how the camera at path is captured for the containers
// that share it: at the largest size any of their apps needs captured. ok is false for a
// camera no container shares.
func (s *VideoService) sharedCaptureOf(path string) (capture sharedCapture, ok bool) {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	var largest *shareRecord
	var largestID string
	for id, c := range s.shares.containers {
		if c == nil {
			continue
		}
		for _, r := range c.shares {
			if r == nil || r.cameraPath != path || r.cameraAbsent {
				continue
			}
			capture.apps = append(capture.apps, id)
			// An app at the size a capture chooses anyway goes before one
			// that states it, and then the first container by name, so the
			// answer never depends on the order the records are walked in.
			if largest == nil || sizeIsLarger(r.captureSize(), largest.captureSize()) ||
				(r.captureSize() == largest.captureSize() && (largest.sized && !r.sized || largest.sized == r.sized && id < largestID)) {
				largest, largestID = r, id
			}
			break
		}
	}
	if largest == nil {
		return sharedCapture{}, false
	}
	slices.Sort(capture.apps)
	capture.mode, capture.sized = largest.mode.at(largest.captureSize()), largest.sized
	return capture, true
}

// atSharedSize is the request the capture of the camera at path is started
// with for req (sharedCapture.startRequest).
func (s *VideoService) atSharedSize(path string, req *agentpb.StreamVideoRequest) *agentpb.StreamVideoRequest {
	capture, _ := s.sharedCaptureOf(path)
	return capture.startRequest(req)
}

// sizeRestartCause is what a stream or a recording is told when the capture
// it read was restarted because the apps that share the camera now call for
// another size.
const sizeRestartCause = "the size the camera is captured at for the apps that share it changed to %s"

func (c sharedCapture) describeSize() string {
	if len(c.apps) == 0 || !c.sized {
		return "the size a capture that names none chooses"
	}
	return c.mode.size().String()
}

// restartCauseFor is the cause a hub restarted for c gives its subscribers:
// the change of size, for a hub that ran at the size the shares called for
// before, and "" for one a client started at parameters of its own. Callers
// hold old.mu.
func (c sharedCapture) restartCauseFor(old *deviceHub) string {
	if !old.startedForShares && (old.width != 0 || old.height != 0 || old.framerate != 0) {
		return ""
	}
	return fmt.Sprintf(sizeRestartCause, c.describeSize())
}

// restartCaptureAtSharedSize ends the camera's capture when it runs at
// another size than the apps that share it now call for, so that its
// subscribers join one at that size: a deploy or a removal changed the
// largest size among them. A capture a client holds at parameters of its own
// is left to the rules that client is under, and so is one a recording
// asserts parameters on. The subscribers of the ended capture find it
// restarted, as after a takeover, and a recording notes the cause.
func (s *VideoService) restartCaptureAtSharedSize(path string) {
	capture, shared := s.sharedCaptureOf(path)
	s.mu.Lock()
	old, exists := s.hubs[path]
	if !exists || old.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	old.mu.Lock()
	cause := capture.restartCauseFor(old)
	runs := capture.runs(old)
	if !shared {
		runs = !old.startedForShares
	}
	if runs || cause == "" || old.heldByCaptureLocked() {
		old.mu.Unlock()
		s.mu.Unlock()
		return
	}
	old.restarted, old.restartedForShare, old.restartedBecause = true, true, cause
	old.mu.Unlock()
	delete(s.hubs, path)
	old.cancel()
	s.mu.Unlock()
	s.logger.Info("camera share restarting camera producer: "+cause, zap.String("device", path), zap.Strings("containers", capture.apps))
}

// scaledDownTo is the layout of pictures scaled down to size, and pictures
// itself for a size that is not smaller: nothing is scaled up.
func scaledDownTo(pictures *agentpb.RawFormat, size appconfig.CameraSize) *agentpb.RawFormat {
	if pictures == nil || !sizeIsLarger(pictureSizeOf(pictures), size) || pictures.GetWidth() == 0 {
		return pictures
	}
	return &agentpb.RawFormat{Width: size.Width, Height: size.Height, Fourcc: pictures.GetFourcc(),
		BytesPerLine: pictures.GetBytesPerLine() / pictures.GetWidth() * size.Width}
}

// squareSizes makes again the nodes of the camera at path whose size is no
// longer the one the apps deployed on it give them, and restarts its capture
// when that runs at another size than they call for. It is run after every
// deploy and removal, which are what change the largest size among a camera's
// apps. A node of the camera's own frames is at the capture's size, and a
// node of H.264 the agent encodes at the encoder's; a pixels node keeps its
// own app's size whatever the others ask for.
func (s *VideoService) squareSizes(path string) {
	s.shares.ops.Lock()
	defer s.shares.ops.Unlock()
	s.squareSizesLocked(path)
}

// squareSizesOfLocked is squareSizesLocked for each camera of recs.
func (s *VideoService) squareSizesOfLocked(recs []*shareRecord) {
	var paths []string
	s.shares.mu.Lock()
	for _, r := range recs {
		if !slices.Contains(paths, r.cameraPath) {
			paths = append(paths, r.cameraPath)
		}
	}
	s.shares.mu.Unlock()
	for _, path := range paths {
		s.squareSizesLocked(path)
	}
}

// staleSizedNode is a node that is no longer at the mode its app has: mode is
// the one it is made again at, and why says what changed.
type staleSizedNode struct {
	containerID, appID string
	r                  *shareRecord
	mode               sharedMode
	why                string
}

const (
	remadeForOtherApps = "the sizes of the camera's other apps changed"
	remadeAtAdoption   = "an earlier agent stored it at another mode than a share made now gets"
)

// squareSizesLocked is squareSizes for callers that hold s.shares.ops.
func (s *VideoService) squareSizesLocked(path string) {
	defer s.restartCaptureAtSharedSize(path)
	if s.sharesStopped() {
		return
	}
	s.shares.mu.Lock()
	inUse := s.sizesInUseLocked(path, "")
	var stale []staleSizedNode
	for id, c := range s.shares.containers {
		if c == nil {
			continue
		}
		for _, r := range c.shares {
			if r == nil || r.cameraPath != path || r.cameraAbsent || r.retired || !r.mode.compressed() {
				continue
			}
			size := inUse.capture
			if r.encoded {
				size = inUse.encoded
			}
			if size != r.mode.size() {
				mode := r.mode.at(size)
				mode.MaxFrameBytes = maxFrameBytes
				stale = append(stale, staleSizedNode{id, c.app, r, mode, remadeForOtherApps})
			}
		}
	}
	s.shares.mu.Unlock()
	sort.Slice(stale, func(i, j int) bool { return stale[i].containerID < stale[j].containerID })
	if len(stale) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(s.serviceContext(), cameraShareCreateBudget)
	defer cancel()
	for _, node := range stale {
		s.remakeShareAt(ctx, node)
	}
}

// remakeShareAt retires a record whose node is no longer at the mode its app
// has (the sizes of the camera's other apps changed, or an adopted node was
// stored at another mode) and makes its node again at that mode, as a
// container created again with other settings has its node made again. The
// new record is stored before the old one is retired, so a running container
// keeps its mount namespace, and the camera is covered with the new node in
// it. The app reads the new node when it opens the camera again. whyNot is
// why the node could not be made again, and keeps its mode. Callers hold
// s.shares.ops.
func (s *VideoService) remakeShareAt(ctx context.Context, stale staleSizedNode) (whyNot string) {
	old, containerID, mode := stale.r, stale.containerID, stale.mode
	log := s.shareLogger()
	keeps := func(why string) {
		whyNot = why
		log.Warn(fmt.Sprintf("camera share: %s: %s: its node keeps %s and is not made again as %s (%s): %s",
			containerID, old.cameraName, old.mode, mode, stale.why, why))
	}
	nr, made, reason := s.makeShareNode(ctx, old.cameraName)
	if reason != "" {
		keeps(reason)
		return
	}
	nodePath := shareNodePath(nr)
	node, err := s.openCameraShareNode(nodePath, mode)
	if err != nil {
		s.unmakeShareNode(nr, old.cameraName, made)
		keeps(err.Error())
		return
	}
	s.shares.mu.Lock()
	r := &shareRecord{cameraName: old.cameraName, cameraPath: old.cameraPath, cameraAbsent: old.cameraAbsent, mode: node.Mode(),
		size: old.size, needs: old.needs, sized: old.sized, encoded: old.encoded, askedSize: old.askedSize, askedSizeWhyNot: old.askedSizeWhyNot,
		stamp: old.stamp, preset: old.preset, askedFormat: old.askedFormat, askedWhyNot: old.askedWhyNot, settingsNote: old.settingsNote,
		node: nr, camera: old.camera, nodeMade: made, siblings: slices.Clone(old.siblings)}
	retired := old.retired
	s.shares.mu.Unlock()
	var start func()
	refused := shareRefusedRemoved
	if !retired {
		start, refused = s.storeShare(containerID, stale.appID, r, node, nil)
	}
	if refused != "" {
		s.closeShareWriter(nodePath, node)
		s.unmakeShareNode(nr, old.cameraName, made)
		keeps(refused)
		return
	}
	s.retireShares(containerID, []*shareRecord{old})
	start()
	log.Info(fmt.Sprintf("camera share: %s: its share of %s was %s and is made again as %s through %s: %s",
		containerID, old.cameraName, describeShareNode(old.mode, old.stamp), describeShareNode(r.mode, r.stamp), nodePath, stale.why))
	s.shares.mu.Lock()
	var ns *devcover.Namespace
	if c := s.shares.containers[containerID]; c != nil {
		ns = c.ns
	}
	s.shares.mu.Unlock()
	if ns != nil && s.coverWhereUncovered(containerID, []*shareRecord{r}, ns, "its node was made again at another size") {
		s.persistCameraShares()
	}
	return ""
}

// squareAdoptedShare gives an adopted record what the rules give its app
// today (decision): the size its app has, never the one its node was stored
// at, and the listed size the camera is captured at for it. A node that is at
// another mode than the decision's is made again through remakeShareAt, as a
// deploy or a removal makes one again; only a node that cannot be made again
// (no free node number, or the new node cannot be opened or stored) keeps
// its mode, and the camera's listing then tells the user to redeploy the app
// with that reason. The camera's other nodes and its capture follow.
func (s *VideoService) squareAdoptedShare(ctx context.Context, containerID, path string, r *shareRecord, decision shareDecision) {
	s.shares.ops.Lock()
	defer s.shares.ops.Unlock()
	s.shares.mu.Lock()
	c := s.shares.containers[containerID]
	if r.retired || c == nil || !slices.Contains(c.shares, r) {
		s.shares.mu.Unlock()
		return
	}
	appID, stored := c.app, r.mode
	sized := decision.Size != decision.Default
	changed := r.size != decision.Size || r.sized != sized || r.needs != decision.Needs || r.encoded != decision.Encoded ||
		r.askedSize != decision.AskedSize || r.askedSizeWhyNot != decision.AskedSizeWhyNot
	r.size, r.sized, r.needs, r.encoded = decision.Size, sized, decision.Needs, decision.Encoded
	r.askedSize, r.askedSizeWhyNot = decision.AskedSize, decision.AskedSizeWhyNot
	stale := !decision.Mode.asksWhat(stored)
	s.shares.mu.Unlock()
	if !changed && !stale {
		return
	}
	if stale {
		if whyNot := s.remakeShareAt(ctx, staleSizedNode{containerID, appID, r, decision.Mode, remadeAtAdoption}); whyNot != "" {
			s.shares.mu.Lock()
			r.modeNote = fmt.Sprintf("redeploy the app: its node keeps %s, and the camera's shared mode is now %s; the node could not be made again: %s", stored, decision.Mode, whyNot)
			s.shares.mu.Unlock()
			s.shareLogger().Warn(fmt.Sprintf("camera share: %s: adopted %s's node at the mode an earlier agent stored, %s, but a share made now would get %s; "+
				"the node could not be made again (%s), so redeploy the app to share the camera at %s",
				containerID, r.cameraName, stored, decision.Mode, whyNot, decision.Mode))
		}
	}
	s.persistCameraShares()
	s.squareSizesLocked(path)
}
