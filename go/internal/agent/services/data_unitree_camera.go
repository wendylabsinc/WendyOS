package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const unitreeVideoClock = "UNITREE_RTP_90KHZ/AGENT_RECEIPT"

func unitreeVideoSerial(id string) (string, bool) {
	serial, prefix := strings.CutPrefix(id, unitreeCameraPrefix)
	serial, suffix := strings.CutSuffix(serial, ":front")
	return serial, prefix && suffix && unitree.ValidSerial(serial)
}

// The pairing owner opens a video-only subscription. The episode keeps that
// exact connection until Stop or disconnect, even if a different robot pairs.
func (a *cameraDataAdapter) startUnitreeCamera(ctx context.Context, session data.CaptureSession, source data.Source, serial string) (*cameraCapture, error) {
	robots := a.video.unitreeCameras.Load()
	if robots == nil {
		return nil, errors.New("robot camera service unavailable")
	}
	paired, err := robots.pairedLink(ctx, serial)
	if err != nil {
		return nil, err
	}
	link, ok := paired.(unitreeStreamLink)
	if !ok {
		return nil, errors.New("paired robot cannot stream video")
	}
	_, frames, unsubscribe, err := link.Subscribe(nil, true)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(session.Directory, "cameras", safeCaptureName(source.ID))
	if err = os.MkdirAll(dir, 0750); err != nil {
		unsubscribe()
		return nil, err
	}
	index, err := os.OpenFile(filepath.Join(dir, "index.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		unsubscribe()
		return nil, err
	}
	// The RPC can end after the first frame. Stop owns the recording's lifetime.
	runCtx, cancel := context.WithCancel(a.video.ctx)
	c := &cameraCapture{
		ctx: runCtx, cancel: cancel, done: make(chan struct{}), ready: make(chan error, 1),
		dir: dir, index: index, source: source, session: session,
		mode: "continuous", lastSnapshotIdx: -1, presetNotApplied: presetIgnoredOwnH264,
		ownFramesAreVideo: true, ownFramesCodec: agentpb.VideoCodec_VIDEO_CODEC_H264,
		result: data.CaptureResult{SourceID: source.ID, ClockDomain: unitreeVideoClock, DropAccounting: "unknown_transport_drops"},
	}
	if capture := source.Capture; capture != nil {
		c.rateCap = capture.Rate
		if interval := snapshotInterval(capture); interval > 0 {
			c.mode, c.interval = captureModeSnapshot, interval.Nanoseconds()
		}
		if capture.MaxResolution != "" {
			c.notes = append(c.notes, "the Go2 records at its native resolution regardless of max_resolution")
		}
	}
	go func() {
		defer close(c.done)
		defer cancel()
		defer unsubscribe()
		err := c.recordUnitreeFrames(link.Done(), frames)
		c.runErr = errors.Join(err, c.closeSegment(), index.Sync(), index.Close())
		_, end, _, _ := c.receiptNow()
		if c.mode == captureModeSnapshot {
			c.finishSnapshotAccounting(end)
		}
		c.finishResultDetail(end)
		if c.maxCanonicalError > 0 {
			c.result.MappingError = &c.maxCanonicalError
		}
		if c.result.Count == 0 && c.runErr == nil {
			c.signalReady(errors.New("Go2 camera capture ended before its first frame"))
		} else {
			c.signalReady(c.runErr)
		}
	}()
	timer := time.NewTimer(firstCameraFrameWait)
	defer timer.Stop()
	select {
	case err = <-c.ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errors.New("timed out waiting for a decodable Go2 camera frame")
	}
	if err != nil {
		_, _ = c.Stop(context.Background())
		return nil, err
	}
	return c, nil
}

func (c *cameraCapture) recordUnitreeFrames(disconnected <-chan struct{}, frames <-chan unitree.VideoFrame) error {
	var parameters h264ParameterSets
	for {
		select {
		case <-c.ctx.Done():
			return nil
		case <-disconnected:
			return errors.New("Go2 camera disconnected")
		case f, ok := <-frames:
			if !ok {
				return errors.New("Go2 camera stream closed")
			}
			if len(f.AnnexB) == 0 || f.Received.IsZero() {
				continue
			}
			payload, _ := parameters.inline(f.AnnexB, true)
			frame := &videoFrame{data: payload, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, auAligned: true,
				native: true, sampleID: f.SampleID, tsNs: uint64(f.Received.UnixNano()), nativeClock: unitreeVideoClock,
				nativeNs: int64(f.RTPTimestamp) * int64(time.Second) / 90000}
			if err := c.handleFrame(frame); errors.Is(err, errAwaitCameraRandomAccess) {
				continue
			} else if err != nil {
				return fmt.Errorf("writing Go2 camera: %w", err)
			}
			if c.result.Count != 0 {
				c.signalReady(nil)
			}
		}
	}
}
