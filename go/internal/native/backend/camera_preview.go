package backend

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Preview sessions own their connection and event queue. They never replace the
// interactive device, and all handles are retired before an account switch.
type cameraPreviews struct {
	mu      sync.Mutex
	next    uint64
	blocked bool
	entries map[uint64]*cameraPreview
}
type cameraPreview struct {
	mu      sync.Mutex
	backend *Backend
	request uint64
	secure  bool
	played  bool
	ctx     context.Context
	cancel  context.CancelFunc
}

func (b *Backend) PreviewCreate() uint64 {
	p := &b.previews
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.blocked {
		return 0
	}
	if p.entries == nil {
		p.entries = make(map[uint64]*cameraPreview)
	}
	p.next++
	child := newBackend(b.services, b.pairingPolicy)
	// Use the parent's scoped transport, including its mobile tunnel lifetime.
	child.connectTarget = b.connectTarget
	child.appTunnelContext = b.appTunnelContext
	ctx, cancel := context.WithCancel(context.Background())
	p.entries[p.next] = &cameraPreview{backend: child, request: child.ReserveConnection(), ctx: ctx, cancel: cancel}
	return p.next
}
func (b *Backend) preview(id uint64) *cameraPreview {
	b.previews.mu.Lock()
	defer b.previews.mu.Unlock()
	return b.previews.entries[id]
}
func (b *Backend) PreviewCameras(id uint64, selector string, secure bool) ([]*pb.VideoDevice, error) {
	p := b.preview(id)
	if p == nil {
		return nil, errors.New("camera preview is closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	// Redialing ends the playing stream without an error event. Refresh over
	// the current connection; redial for another target or a lost connection.
	var rows []*pb.VideoDevice
	var err error
	connected := p.backend.deviceSelector == selector && p.secure == secure
	if connected {
		rows, err = p.backend.Cameras()
	}
	if !connected || (err != nil && p.ctx.Err() == nil) {
		if _, err := p.backend.ConnectTargetRequest(selector, false, p.request, secure); err != nil {
			return nil, err
		}
		p.secure = secure
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		rows, err = p.backend.Cameras()
	}
	if err == nil {
		p.backend.cameraDevices = make(map[uint32]*pb.VideoDevice, len(rows))
		for _, row := range rows {
			p.backend.cameraDevices[row.GetId()] = row
		}
	}
	if p.ctx.Err() != nil {
		return nil, p.ctx.Err()
	}
	return rows, err
}
func (b *Backend) PreviewPlay(id uint64, stableID string) error {
	return b.previewPlay(id, stableID, false)
}

// PreviewPlayOnce binds an Apple event sequence to a single stream. A reader
// may still own a partial batch after the native queue has been drained.
func (b *Backend) PreviewPlayOnce(id uint64, stableID string) error {
	return b.previewPlay(id, stableID, true)
}

func (b *Backend) previewPlay(id uint64, stableID string, once bool) error {
	p := b.preview(id)
	if p == nil {
		return errors.New("camera preview is closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if once && p.played {
		return errors.New("create a new preview to play another stream")
	}
	if stableID == "" {
		return errors.New("this sensor is no longer connected to the device")
	}
	device, err := camera.Select(slices.Collect(maps.Values(p.backend.cameraDevices)), stableID)
	if errors.Is(err, camera.ErrAmbiguous) {
		return errors.New("camera identity is ambiguous; refresh sensors")
	}
	if err != nil {
		return errors.New("this sensor is no longer connected to the device")
	}
	// Every stream of this preview uses the handle id, so it plays one sensor
	// at a time. Stop the current one before starting another.
	p.backend.mu.Lock()
	p.backend.stopCameras()
	p.backend.mu.Unlock()
	if err := p.backend.StartCamera(device.GetId(), id, p.backend.session, stableID); err != nil {
		return err
	}
	p.played = true
	return nil
}
func (b *Backend) PreviewPoll(id uint64) []Event {
	p := b.preview(id)
	if p == nil || p.ctx.Err() != nil {
		return nil
	}
	return p.backend.Poll()
}

// PreviewWait blocks for a nonempty, ordered batch of at most 32 events.
// Use one consumer per preview. PreviewCancel, PreviewClose and account
// retirement unblock a pending wait and return an empty terminal batch.
func (b *Backend) PreviewWait(id uint64) []Event {
	p := b.preview(id)
	if p == nil || p.ctx.Err() != nil {
		return []Event{}
	}
	select {
	case <-p.ctx.Done():
		return []Event{}
	case first := <-p.backend.events:
		p.backend.reader.mu.Lock()
		batch := p.backend.drainEvents([]Event{first})
		p.backend.reader.mu.Unlock()
		if p.ctx.Err() != nil {
			return []Event{}
		}
		return batch
	}
}

func (p *cameraPreview) stop() {
	p.cancel()
	p.backend.ReserveConnection()
	p.backend.cancelOperation()
}

// Cancellation is nonblocking, so Swift can interrupt a dial from its task's
// cancellation handler. Close joins cleanup off the main actor afterwards.
func (b *Backend) PreviewCancel(id uint64) {
	if p := b.preview(id); p != nil {
		p.stop()
	}
}
func (b *Backend) PreviewClose(id uint64) {
	b.previews.mu.Lock()
	p := b.previews.entries[id]
	delete(b.previews.entries, id)
	b.previews.mu.Unlock()
	if p == nil {
		return
	}
	p.stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	// Do not call Shutdown: the embedded mesh belongs to the root backend.
	_ = p.backend.Disconnect()
}
func (b *Backend) previewsReset(blocked bool) {
	b.previews.mu.Lock()
	b.previews.blocked = blocked
	entries := b.previews.entries
	b.previews.entries = nil
	b.previews.mu.Unlock()
	for _, p := range entries {
		p.stop()
	}
	for _, p := range entries {
		p.mu.Lock()
		_ = p.backend.Disconnect()
		p.mu.Unlock()
	}
}

// RetirePreviews retires every preview before change switches the macOS
// account, then accepts new previews again. iOS does this in SetMobileState.
func (b *Backend) RetirePreviews(change func() error) error {
	b.deviceWiFiReset(true)
	b.previewsReset(true)
	defer func() {
		b.deviceWiFi.mu.Lock()
		b.deviceWiFi.blocked = false
		b.deviceWiFi.mu.Unlock()
		b.previews.mu.Lock()
		b.previews.blocked = false
		b.previews.mu.Unlock()
	}()
	return change()
}

func (b *Backend) PreviewApps(id uint64) ([]*pb.AppContainer, error) {
	p := b.preview(id)
	if p == nil {
		return nil, errors.New("camera preview is closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	return p.backend.Apps()
}
func (b *Backend) PreviewOpenApp(id uint64, app string) (string, error) {
	p := b.preview(id)
	if p == nil {
		return "", errors.New("camera preview is closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	return p.backend.OpenApp(app, p.backend.session)
}
