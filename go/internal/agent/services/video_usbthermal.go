package services

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// A USB thermal camera the agent drives itself (usbthermal) is two things.
// The picture it draws of the scene is a camera: this file lists it and hands
// its pictures to a camera hub as one capture source (nativeUSBThermalSource).
// The temperatures it measures are a sensor (usbthermal_sensor.go).
//
// The camera has no kernel node. Its place among the cameras is the device
// number its driver gives it and the path that number names, which nothing
// can open: every capture of it is the hub's.

// usbThermalDriver is what the agent needs of the driver. *usbthermal.Manager
// provides it.
type usbThermalDriver interface {
	// List reads sysfs only and opens no camera.
	List() []usbthermal.Listing
	// A camera streams while it has a subscription and is left idle when its
	// last one ends.
	SubscribePictures(ctx context.Context, stableID string) (<-chan usbthermal.Frame, error)
	SubscribeRaw(ctx context.Context, stableID string) (<-chan usbthermal.RawFrame, error)
	LastError(stableID string) error
	Close()
}

// NewUSBThermalDriver starts the driver of the USB thermal cameras that have
// no kernel driver. Close it after everything that reads from it has stopped.
func NewUSBThermalDriver(ctx context.Context, logger *zap.Logger) *usbthermal.Manager {
	return usbthermal.NewManager(ctx, usbthermal.Options{
		Logger: logger,
		// A camera the kernel puts at a number keeps it.
		IDTaken: func(id uint32) bool {
			_, err := os.Lstat(fmt.Sprintf("/dev/video%d", id))
			return err == nil
		},
	})
}

// SetUSBThermalDriver makes the cameras driver drives cameras of this
// service. Call once at startup, before serving.
func (s *VideoService) SetUSBThermalDriver(driver usbThermalDriver) { s.usbThermal = driver }

// Vars so tests can shorten them.
var (
	// The camera's start sequence takes about four seconds and the driver
	// retries a refused one, so the first picture is given time for two.
	usbThermalFirstFrameTimeout = 20 * time.Second
	usbThermalStallTimeout      = 10 * time.Second
)

const (
	usbThermalRawWhy = "this camera's pictures are handed on as JPEG; its temperatures are a sensor topic, not raw frames"
	// usbThermalNoNode is why no app gets a node of its own for such a camera.
	usbThermalNoNode = "the agent drives this camera over USB itself, so it has no device node in /dev for an app's node to stand at"
)

func usbThermalPath(l usbthermal.Listing) string { return fmt.Sprintf("/dev/video%d", l.ID) }

// usbThermalAt is the attached camera whose device number path names.
func (s *VideoService) usbThermalAt(path string) (usbthermal.Listing, bool) {
	num, ok := strings.CutPrefix(path, "/dev/video")
	if s.usbThermal == nil || !ok {
		return usbthermal.Listing{}, false
	}
	id, err := strconv.ParseUint(num, 10, 32)
	if err != nil || id < usbthermal.IDBandStart || id > usbthermal.IDBandEnd {
		return usbthermal.Listing{}, false
	}
	for _, l := range s.usbThermal.List() {
		if uint64(l.ID) == id {
			return l, true
		}
	}
	return usbthermal.Listing{}, false
}

func (s *VideoService) listUSBThermalCameras() []*agentpb.VideoDevice {
	if s.usbThermal == nil {
		return nil
	}
	var out []*agentpb.VideoDevice
	for _, l := range s.usbThermal.List() {
		out = append(out, &agentpb.VideoDevice{
			Id: l.ID, Name: l.Name, Path: usbThermalPath(l), StableId: l.StableID, Model: l.Model,
			Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_USB, Driver: "usbfs", Online: true,
			// The format its frames are handed on in. A client that goes by a
			// camera's name alone would take this one for a camera whose raw
			// frames hold temperatures.
			PixelFormats: []string{fourccName(compressedNodeFormats[videoCodecMJPEG].v4l2)},
		})
	}
	return out
}

// usbThermalDeviceID resolves the stable ID of an attached camera.
func (s *VideoService) usbThermalDeviceID(stableID string) (uint32, bool) {
	if s.usbThermal == nil {
		return 0, false
	}
	for _, l := range s.usbThermal.List() {
		if l.StableID == stableID {
			return l.ID, true
		}
	}
	return 0, false
}

// nativeUSBThermalSource hands on the pictures of a USB thermal camera the
// agent drives itself, each as one whole JPEG, so everything a webcam's own
// JPEG frames get is theirs too.
var nativeUSBThermalSource = nativeCaptureSource{
	format: "USB thermal picture",
	applies: func(s *VideoService, path string) bool {
		_, attached := s.usbThermalAt(path)
		return attached
	},
	frames: (*VideoService).usbThermalFrames,
	accept: func(s *VideoService, cam localCamera) (func(context.Context) error, string) {
		if cam.hub == nil {
			return nil, "the capture does not feed a camera hub"
		}
		return func(ctx context.Context) error { return s.captureUSBThermalPictures(ctx, cam) }, ""
	},
	gaveWay:  func(*VideoService, localCamera, error) (string, bool) { return "", false },
	nodeless: usbThermalNoNode,
}

func (s *VideoService) usbThermalFrames(path string, req *agentpb.StreamVideoRequest) (frames ownFrames, declined string, passes bool) {
	l, attached := s.usbThermalAt(path)
	if !attached {
		return ownFrames{}, "the camera is no longer connected", false
	}
	width, height := uint32(l.Layout.Width), uint32(l.Layout.Height)
	if why := usbThermalRequestNotServed(req, l.Name, width, height); why != nil {
		return ownFrames{}, status.Convert(why).Message(), false
	}
	if _, err := s.derivedLayerFor(nil, videoCodecMJPEG, path, width, height, 0); err != nil {
		return ownFrames{}, fmt.Sprintf("pictures and H.264 cannot be derived from its frames on this device: %v", err), false
	}
	// The camera states no frame rate.
	return ownFrames{codec: videoCodecMJPEG, width: width, height: height}, "", false
}

func usbThermalRequestNotServed(req *agentpb.StreamVideoRequest, name string, width, height uint32) error {
	switch {
	case req.GetCodec() == agentpb.VideoCodec_VIDEO_CODEC_RAW:
		return errRawUnavailable(usbThermalRawWhy)
	case req.GetFramerate() != 0:
		return status.Errorf(codes.InvalidArgument, "%s runs at its own frame rate; omit the requested frame rate", name)
	case (req.GetWidth() != 0 || req.GetHeight() != 0) && (req.GetWidth() != width || req.GetHeight() != height):
		return status.Errorf(codes.InvalidArgument, "%s sends %dx%d and no other size; omit the requested size", name, width, height)
	}
	return nil
}

// captureUSBThermalPictures hands the camera's pictures to its hub until ctx
// ends or the camera delivers none for too long. Its subscription is what
// keeps the camera streaming: when the hub's last subscriber leaves, ctx ends,
// the subscription with it, and the driver leaves the camera idle.
func (s *VideoService) captureUSBThermalPictures(ctx context.Context, cam localCamera) error {
	l, attached := s.usbThermalAt(cam.path)
	if !attached {
		return status.Errorf(codes.NotFound, "camera %s is no longer connected", cam.path)
	}
	width, height := uint32(l.Layout.Width), uint32(l.Layout.Height)
	if err := usbThermalRequestNotServed(cam.req, l.Name, width, height); err != nil {
		return err
	}
	layer, err := s.derivedLayerFor(cam.hub, videoCodecMJPEG, cam.path, width, height, 0)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "pictures and H.264 cannot be derived from the frames of %s on this device: %v", l.Name, err)
	}
	clock := readProducedClock()
	if clock.monotonicNs == 0 {
		return status.Errorf(codes.Internal, "the monotonic clock cannot be read, so %s has no capture times", l.Name)
	}
	// A capture that ends by itself must end its subscription too.
	ctx, leave := context.WithCancel(ctx)
	defer leave()
	pictures, err := s.usbThermal.SubscribePictures(ctx, l.StableID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "%s: %v", l.Name, err)
	}
	s.logger.Info("capturing USB thermal camera", zap.String("camera", l.StableID), zap.Uint32("id", l.ID))
	send := cam.sendDeciding(func() { layer.offerTo(cam.sink) })
	return s.captureDeriving(ctx, cam.hub, layer, func(ctx context.Context) error {
		var numbers frameCounter16
		waitFor := usbThermalFirstFrameTimeout
		wait := time.NewTimer(waitFor)
		defer wait.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wait.C:
				why := "the driver recorded no error"
				if err := s.usbThermal.LastError(l.StableID); err != nil {
					why = err.Error()
				}
				return status.Errorf(codes.Unavailable, "%s delivered no picture for %s: %s", l.Name, waitFor, why)
			case picture, open := <-pictures:
				if !open {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return status.Errorf(codes.Unavailable, "%s: its driver stopped", l.Name)
				}
				if picture.Width != l.Layout.Width || picture.Height != l.Layout.Height {
					return fmt.Errorf("%s changed from %dx%d to %dx%d", l.Name, width, height, picture.Width, picture.Height)
				}
				encoded, err := usbThermalJPEG(picture)
				if err != nil {
					return status.Errorf(codes.DataLoss, "%s: %v", l.Name, err)
				}
				stamp := frameTimestamp{
					wallNs: uint64(picture.Timestamp.UnixNano()), nativeNs: clock.monotonic(picture.Timestamp), nativeClock: producedFrameClock,
					sequence: numbers.next(picture.Sequence), sequenceValid: true, auAligned: true, native: true,
				}
				if !send(encoded, stamp, videoCodecMJPEG) {
					return nil
				}
				waitFor = usbThermalStallTimeout
				wait.Reset(waitFor)
			}
		}
	})
}

// usbThermalJPEG is a picture as one JPEG frame. The camera draws its scene
// in grey: the brightness of each pixel, with no colour, so the picture is
// compressed as one with none.
func usbThermalJPEG(picture usbthermal.Frame) ([]byte, error) {
	width, height := picture.Width, picture.Height
	if picture.Format != usbthermal.FormatYUY2 || width <= 0 || height <= 0 || len(picture.Data) != width*height*2 {
		return nil, fmt.Errorf("a %dx%d %s picture of %d bytes is not one this agent hands on", width, height, picture.Format, len(picture.Data))
	}
	chromaWidth, chromaHeight := (width+1)/2, (height+1)/2
	neutral := bytes.Repeat([]byte{0x80}, chromaWidth*chromaHeight)
	img := &image.YCbCr{
		Y: make([]byte, width*height), Cb: neutral, Cr: neutral,
		YStride: width, CStride: chromaWidth, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, width, height),
	}
	for i := range img.Y {
		img.Y[i] = picture.Data[2*i]
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: sensorPictureJPEGQuality}); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

// frameCounter16 carries a camera's 16-bit frame counter on past its wrap, so
// a number is never repeated and a lost frame is a gap.
type frameCounter16 struct {
	last    uint16
	number  uint32
	started bool
}

func (c *frameCounter16) next(counter uint16) uint32 {
	if c.started {
		c.number += uint32(counter - c.last)
	} else {
		c.number, c.started = uint32(counter), true
	}
	c.last = counter
	return c.number
}
