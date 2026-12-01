package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Thermal capture stores exact raw samples alongside the encoded preview. Its index
// explicitly names the USB receipt clock and its own sequence; an encoded
// chunk's sample ID is not a measurement frame ID.
// These limitations travel with exported measurements, including partial episodes.
type thermalDataDescriptor struct {
	Version                     int                `json:"version"`
	SourceID                    string             `json:"source_id"`
	MeasurementPreRollSupported bool               `json:"measurement_pre_roll_supported"`
	EncodedFrameAlignment       bool               `json:"encoded_frame_alignment"`
	Delivery                    string             `json:"delivery"`
	TimestampMeaning            string             `json:"timestamp_meaning"`
	Layout                      *agentpb.RawFormat `json:"raw_format"`
}

type thermalDataIndex struct {
	Version                  int                `json:"version"`
	SourceID                 string             `json:"source_id"`
	ByteOffset               int64              `json:"byte_offset"`
	ByteLength               int                `json:"byte_length"`
	Sequence                 uint16             `json:"source_sequence"`
	SequenceDiscontinuity    bool               `json:"sequence_discontinuity,omitempty"`
	ReceiptRealtimeNanos     int64              `json:"usb_receipt_realtime_nanos"`
	RecorderBootNanos        int64              `json:"recorder_receipt_boottime_nanos"`
	RecorderUncertaintyNanos int64              `json:"recorder_receipt_uncertainty_nanos"`
	CanonicalEpisodeNanos    int64              `json:"canonical_episode_nanos"`
	Layout                   *agentpb.RawFormat `json:"raw_format"`
}

type thermalDataCapture struct {
	cancel          context.CancelFunc
	done            chan struct{}
	ready           chan error
	once            sync.Once
	err             error
	count           uint64
	skipped         uint64
	discontinuities uint64
}

func (a *cameraDataAdapter) attachThermalCapture(ctx context.Context, session data.CaptureSession, source data.Source, preview *cameraCapture) error {
	stableID, thermal := strings.CutPrefix(source.ID, usbThermalHubKeyPrefix)
	if !thermal {
		return nil
	}
	if preview.measurements != nil {
		return nil
	}
	capture, err := a.video.startThermalDataCapture(ctx, session, source, stableID)
	if err != nil {
		return err
	}
	preview.measurements = capture
	return nil
}

func (s *VideoService) startThermalDataCapture(ctx context.Context, session data.CaptureSession, source data.Source, stableID string) (*thermalDataCapture, error) {
	listing, ok := s.usbThermalListing(stableID)
	if !ok {
		return nil, fmt.Errorf("thermal camera %s disconnected before recording", stableID)
	}
	dir := filepath.Join(session.Directory, "cameras", safeCaptureName(source.ID))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	payload, err := os.OpenFile(filepath.Join(dir, "thermal.raw"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	index, err := os.OpenFile(filepath.Join(dir, "thermal-index.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		_ = payload.Close()
		return nil, err
	}
	descriptor := thermalDataDescriptor{Version: 1, SourceID: source.ID, Delivery: "exact_stored_samples_bounded_best_effort", TimestampMeaning: "USB receipt realtime; recorder receipt boottime, not hardware exposure time", Layout: usbThermalRawFormat(listing.Layout)}
	description, err := json.MarshalIndent(descriptor, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "thermal.json"), description, 0o640)
	}
	if err != nil {
		_ = payload.Close()
		_ = index.Close()
		return nil, err
	}
	captureCtx, cancel := context.WithCancel(s.serviceContext())
	frames, err := s.usbThermal.SubscribeRaw(captureCtx, stableID)
	if err != nil {
		cancel()
		_ = payload.Close()
		_ = index.Close()
		return nil, err
	}
	capture := &thermalDataCapture{cancel: cancel, done: make(chan struct{}), ready: make(chan error, 1)}
	go capture.run(captureCtx, session, source, usbThermalRawFormat(listing.Layout), frames, payload, index)
	select {
	case err := <-capture.ready:
		if err != nil {
			_, _ = capture.stop()
			return nil, err
		}
		return capture, nil
	case <-ctx.Done():
		_, _ = capture.stop()
		return nil, ctx.Err()
	}
}

func (c *thermalDataCapture) run(ctx context.Context, session data.CaptureSession, source data.Source, layout *agentpb.RawFormat, frames <-chan usbthermal.RawFrame, payload, index *os.File) {
	ready := false
	defer func() {
		c.once.Do(c.cancel)
		c.err = errors.Join(c.err, payload.Sync(), index.Sync(), payload.Close(), index.Close())
		if !ready {
			if c.err == nil {
				c.err = errors.New("thermal capture ended before its first measurement")
			}
			c.ready <- c.err
		}
		close(c.done)
	}()
	writer := json.NewEncoder(index)
	wait := time.NewTimer(usbThermalFirstFrameTimeout)
	defer wait.Stop()
	var offset int64
	var previous uint16
	var seen bool
	var lastWrite int64
	var interval time.Duration
	if source.Capture.EffectiveMode() == captureModeSnapshot {
		interval = source.Capture.IntervalDuration()
	} else if source.Capture != nil && source.Capture.Rate > 0 {
		interval = time.Duration(float64(time.Second) / source.Capture.Rate)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
			c.err = errors.New("thermal measurements stopped while recording; encoded preview alone is not a measurement")
			return
		case frame, ok := <-frames:
			if !ok {
				c.err = errors.New("thermal measurement subscription ended")
				return
			}
			wait.Reset(usbThermalStallTimeout)
			if frame.Width != int(layout.Width) || frame.Height != int(layout.Height) || frame.BytesPerLine != int(layout.BytesPerLine) || len(frame.Data) != int(layout.BytesPerLine*layout.Height) {
				c.err = errors.New("thermal measurement layout changed during recording")
				return
			}
			if err := frame.CheckTemperatures(); err != nil {
				c.err = err
				return
			}
			discontinuity := seen && uint16(frame.Sequence-previous) != 1
			if discontinuity {
				c.discontinuities++
			}
			seen, previous = true, frame.Sequence
			before, receipt, after, err := data.CaptureReceipt()
			if err != nil {
				c.err = fmt.Errorf("timestamping thermal recording: %w", err)
				return
			}
			if c.count > 0 && interval > 0 && receipt-lastWrite < int64(interval) {
				c.skipped++
				continue
			}
			record := thermalDataIndex{Version: 1, SourceID: source.ID, ByteOffset: offset, ByteLength: len(frame.Data), Sequence: frame.Sequence,
				SequenceDiscontinuity: discontinuity, ReceiptRealtimeNanos: frame.Timestamp.UnixNano(), RecorderBootNanos: receipt,
				RecorderUncertaintyNanos: (after - before + 1) / 2, CanonicalEpisodeNanos: receipt - session.RequestBootNanos, Layout: layout}
			n, err := payload.Write(frame.Data)
			if err != nil {
				c.err = err
				return
			}
			if err := writer.Encode(record); err != nil {
				c.err = err
				return
			}
			offset += int64(n)
			lastWrite = receipt
			c.count++
			if !ready {
				ready = true
				c.ready <- nil
			}
		}
	}
}

func (c *thermalDataCapture) stop() (string, error) {
	c.once.Do(c.cancel)
	<-c.done
	return fmt.Sprintf("Thermal sidecar: %d exact raw measurements, %d skipped by capture policy, %d sequence discontinuities; USB receipt timestamps, no thermal pre-roll or encoded-frame alignment asserted.", c.count, c.skipped, c.discontinuities), c.err
}
