package services

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Native apps read the ordinary V4L2 preview, without opening the USB device or
// requiring the usb entitlement. The node stays across reader and agent
// restarts; reader-count events, not container existence, own capture demand.
type usbThermalNativeState struct {
	ops     sync.Mutex
	mu      sync.Mutex
	nodes   map[string]*usbThermalNativeNode
	stopped bool
}

type usbThermalNativeNode struct {
	path   string
	io     shareNodeIO
	cancel context.CancelFunc
	done   chan struct{}
}

func usbThermalNativeLabel(stableID string) string {
	hash := sha256.Sum256([]byte(stableID))
	return fmt.Sprintf("Wendy thermal preview %x", hash[:4])
}

func (s *VideoService) usbThermalNativePath(stableID string) string {
	s.usbThermalNative.mu.Lock()
	defer s.usbThermalNative.mu.Unlock()
	if node := s.usbThermalNative.nodes[stableID]; node != nil {
		return node.path
	}
	return ""
}

func (s *VideoService) isUSBThermalNativeNode(path string) bool {
	s.usbThermalNative.mu.Lock()
	defer s.usbThermalNative.mu.Unlock()
	for _, node := range s.usbThermalNative.nodes {
		if node.path == path {
			return true
		}
	}
	// Retained nodes must not be rediscovered as independent physical cameras
	// during an agent restart, before the owning USB camera is adopted.
	if s.readDeviceName != nil {
		name, _ := s.readDeviceName(filepath.Base(path))
		return strings.HasPrefix(name, "Wendy thermal preview ")
	}
	return false
}

func (s *VideoService) ensureUSBThermalNativeNodes(ctx context.Context) error {
	if s.usbThermal == nil || s.loopback == nil {
		return nil
	}
	state := &s.usbThermalNative
	state.ops.Lock()
	defer state.ops.Unlock()
	state.mu.Lock()
	stopped := state.stopped
	state.mu.Unlock()
	if stopped {
		return context.Canceled
	}
	// Kernel removal/event-poll failure closes Counts and ends the pump. Reap
	// that writer before adopting a retained node or allocating a replacement.
	state.mu.Lock()
	var ended []*usbThermalNativeNode
	for stableID, node := range state.nodes {
		select {
		case <-node.done:
			ended = append(ended, node)
			delete(state.nodes, stableID)
		default:
		}
	}
	state.mu.Unlock()
	for _, node := range ended {
		node.cancel()
		s.closeShareWriter(node.path, node.io)
	}
	var errs []error
	for _, camera := range s.usbThermal.List() {
		if s.usbThermalNativePath(camera.StableID) != "" {
			continue
		}
		if err := s.ensureUSBThermalNativeNode(ctx, camera); err != nil {
			errs = append(errs, fmt.Errorf("%s native preview: %w", camera.StableID, err))
		}
	}
	return errors.Join(errs...)
}

// Called with native.ops held. It reuses the established share-node writer and
// pump, including fresh-start, queue limits and safe kernel-node creation.
func (s *VideoService) ensureUSBThermalNativeNode(ctx context.Context, camera usbthermal.Listing) error {
	label := usbThermalNativeLabel(camera.StableID)
	mode := sharedMode{Width: uint32(camera.Layout.Width), Height: uint32(camera.Layout.Height), Fourcc: "YUYV", BytesPerLine: uint32(camera.Layout.RowBytes())}
	path := ""
	if s.globDevices != nil && s.readDeviceName != nil {
		paths, err := s.globDevices()
		if err != nil {
			return err
		}
		for _, candidate := range paths {
			name, _ := s.readDeviceName(filepath.Base(candidate))
			if name == label {
				if path != "" {
					return fmt.Errorf("multiple retained nodes have identity %s", label)
				}
				path = candidate
			}
		}
	}
	var made time.Time
	var nr int
	if path == "" {
		var why string
		nr, made, why = s.makeShareNode(ctx, label)
		if why != "" {
			return errors.New(why)
		}
		path = shareNodePath(nr)
	}
	node, err := s.openCameraShareNode(path, mode)
	if err != nil {
		if !made.IsZero() {
			s.unmakeShareNode(nr, label, made)
		}
		return err
	}
	pumpCtx, cancel := context.WithCancel(s.serviceContext())
	record := &usbThermalNativeNode{path: path, io: node, cancel: cancel, done: make(chan struct{})}
	pump := newSharePump(s.shareLogger(), "camera apps", camera.Name+" preview", node, mode,
		func(ctx context.Context) (shareSubscription, error) {
			return s.subscribeUSBThermalPreview(ctx, camera.StableID)
		})
	s.usbThermalNative.mu.Lock()
	if s.usbThermalNative.nodes == nil {
		s.usbThermalNative.nodes = make(map[string]*usbThermalNativeNode)
	}
	s.usbThermalNative.nodes[camera.StableID] = record
	s.usbThermalNative.mu.Unlock()
	if !made.IsZero() {
		s.forgetPendingShareNode(nr)
	}
	go func() { defer close(record.done); pump.Run(pumpCtx) }()
	return nil
}

func (s *VideoService) stopUSBThermalNativeNodes() {
	state := &s.usbThermalNative
	state.ops.Lock()
	defer state.ops.Unlock()
	state.mu.Lock()
	state.stopped = true
	nodes := state.nodes
	state.nodes = nil
	state.mu.Unlock()
	for _, node := range nodes {
		node.cancel()
	}
	for _, node := range nodes {
		<-node.done
		s.closeShareWriter(node.path, node.io)
	}
}

type usbThermalPreviewSubscription struct {
	frames chan *videoFrame
	cancel context.CancelFunc
	done   chan struct{}
	err    error // set before frames/done close
}

func (p *usbThermalPreviewSubscription) Frames() <-chan *videoFrame { return p.frames }
func (p *usbThermalPreviewSubscription) Restarted() bool            { return false }
func (p *usbThermalPreviewSubscription) Err() error                 { <-p.done; return p.err }
func (p *usbThermalPreviewSubscription) Leave()                     { p.cancel(); <-p.done }

func (s *VideoService) subscribeUSBThermalPreview(ctx context.Context, stableID string) (shareSubscription, error) {
	ctx, cancel := context.WithCancel(ctx)
	frames, err := s.usbThermal.SubscribePictures(ctx, stableID)
	if err != nil {
		cancel()
		return nil, err
	}
	sub := &usbThermalPreviewSubscription{frames: make(chan *videoFrame, 2), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(sub.done)
		defer close(sub.frames)
		defer cancel()
		wait := time.NewTimer(usbThermalFirstFrameTimeout)
		defer wait.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wait.C:
				sub.err = fmt.Errorf("%s stopped supplying preview frames: %v", stableID, s.usbThermal.LastError(stableID))
				return
			case frame, ok := <-frames:
				if !ok {
					sub.err = errors.New("USB thermal preview stopped")
					return
				}
				if frame.Format != usbthermal.FormatYUY2 || frame.Width <= 0 || frame.Height <= 0 || len(frame.Data) != frame.Width*frame.Height*2 {
					sub.err = errors.New("USB thermal preview format changed")
					return
				}
				f := &videoFrame{data: frame.Data, tsNs: uint64(frame.Timestamp.UnixNano()), codec: agentpb.VideoCodec_VIDEO_CODEC_RAW,
					rawFmt: &agentpb.RawFormat{Width: uint32(frame.Width), Height: uint32(frame.Height), Fourcc: "YUYV", BytesPerLine: uint32(frame.Width * 2)}}
				select {
				case sub.frames <- f:
				default:
				}
				wait.Reset(usbThermalStallTimeout)
			}
		}
	}()
	return sub, nil
}
