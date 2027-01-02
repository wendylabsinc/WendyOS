package ros2camera

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

// UVC MJPEG can omit the standard Huffman tables. Obtain their DHT segment
// once from Go's color JPEG encoder, which emits all four tables together.
var defaultHuffmanTables = sync.OnceValue(func() []byte {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		return nil
	}
	data := buf.Bytes()
	i := bytes.Index(data, []byte{0xff, 0xc4})
	if i < 0 || i+4 > len(data) {
		return nil
	}
	end := i + 2 + int(binary.BigEndian.Uint16(data[i+2:]))
	if end > len(data) {
		return nil
	}
	return data[i:end]
})

const maxProbeBytes = 64 << 20 // Match the RTPS fragment budget.

// Keep queued buffers under the manager lock until the decoder takes
// ownership. Scheduled samples can reclaim speculative memory immediately.
// Never evict a running decode or another scheduled reader.
type validation struct {
	frame   Frame
	bytes   int
	pending *h264Pending
}

func (m *Manager) canReserveProbeLocked(size int, preview bool) bool {
	if preview {
		// Leave room for one full RTPS sample even during a native call.
		return size <= maxProbeBytes-(16<<20)-m.probeBytes
	}
	if size > maxProbeBytes {
		return false
	}
	for done, job := range m.queuedPreviews {
		if size <= maxProbeBytes-m.probeBytes {
			break
		}
		delete(m.queuedPreviews, done)
		m.probeBytes -= job.bytes
		job.frame, job.bytes = Frame{}, 0
		if p := job.pending; p != nil {
			m.probeBytes -= p.bytes
			p.next, p.bytes, p.discarded = Frame{}, 0, true
		}
	}
	return size <= maxProbeBytes-m.probeBytes
}

// Each turn owns one check. Closing the slot cancels queued
// work. An already running decoder releases its own byte reservation
// on return, but its result cannot enter a newer subscription.
type validationSlot chan struct{}

func (slot *validationSlot) cancel() {
	if *slot != nil {
		close(*slot)
		*slot = nil
	}
}

// A complete header is no guarantee of a picture. Check one compressed
// replacement at a time off the DDS reader. A damaged picture on one
// H.264 trial must not discard the only keyframe on the other one.
func (m *Manager) checkReplacement(cam *cameraState, key writerKey, probe *publisherTrial, path string, frame Frame, now time.Time, sampleBytes int, sn rtps.SequenceNumber) {
	m.mu.Lock()
	slot := &cam.check
	preview := probe != nil && probe.preview
	if probe != nil {
		slot = &probe.check
		// A pending preview can still deliver a valid picture. It cannot
		// occupy the scheduled check or spend its failure allowance.
		if preview {
			slot = &probe.previewCheck
		}
	}
	if (probe != nil && cam.recovery.trial(key.guid) != probe) || *slot != nil || !m.canReserveProbeLocked(sampleBytes, preview) || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	var stream *h264Probe
	var pending *h264Pending
	var prior validationSlot
	if frame.Codec == CodecH264 {
		stream = cam.selectedH264
		if probe != nil {
			stream = &probe.h264
		}
		pending = &h264Pending{preview: preview, firstSN: sn, lastSN: sn}
		if current := stream.pending; current != nil && current.preview && sn > 0 && sn < current.firstSN {
			// The higher sequence still owns the reference buffer. Keep
			// this older keyframe only as a fallback if validation fails.
			prior = probe.previewCheck
		} else {
			if current != nil {
				// A later keyframe has its own chain of reference pictures.
				current.lost = true
			}
			stream.pending = pending
		}
	}
	done := make(validationSlot)
	*slot = done
	job := &validation{frame: frame, bytes: sampleBytes, pending: pending}
	if preview {
		if m.queuedPreviews == nil {
			m.queuedPreviews = make(map[validationSlot]*validation)
		}
		m.queuedPreviews[done] = job
	}
	m.probeBytes += sampleBytes
	m.mu.Unlock()
	m.wg.Go(func() {
		// Queued checks can release their buffers on shutdown without
		// waiting for a native decoder call on another camera to return.
		if prior != nil {
			select {
			case <-prior:
			case <-done:
			case <-m.ctx.Done():
			}
		}
		var err error
		select {
		case m.probeSlot <- struct{}{}:
			m.mu.Lock()
			delete(m.queuedPreviews, done)
			current := (*slot == done || cam.check == done) && job.bytes != 0
			m.mu.Unlock()
			if current {
				err = m.validateReplacement(job.frame)
			}
			<-m.probeSlot
		case <-done:
			// A released subscription cannot deliver a picture.
		case <-m.ctx.Done():
			err = m.ctx.Err()
		}
		cam.pumpMu.Lock()
		defer cam.pumpMu.Unlock()
		m.mu.Lock()
		// Promotion can transfer a scheduled keyframe check to the
		// active stream while the decoder is running.
		if stream != nil && cam.check == done {
			slot, probe = &cam.check, nil
		}
		subscribed := *slot == done
		delete(m.queuedPreviews, done)
		if subscribed {
			slot.cancel()
		}
		m.probeBytes -= job.bytes
		if pending != nil {
			if stream.pending == pending {
				stream.pending = nil
			}
			m.probeBytes -= pending.bytes
		}
		current := cam.recovery.trial(key.guid) == probe
		if probe == nil {
			// Reopening a recovered stream uses the same first-picture check.
			current = stream != nil && cam.selectedH264 == stream
		}
		latePreview := preview && probe != nil && !probe.preview
		m.mu.Unlock()
		if !subscribed || !current || job.bytes == 0 {
			return
		}
		if latePreview && stream != nil {
			stream.finishPreview(sn, err == nil)
		}
		if err != nil {
			if latePreview {
				return
			}
			if probe != nil {
				m.rejectProbeFrame(cam, key, probe, err)
			} else {
				m.logCameraErrorOnce(cam, "decoding ROS 2 camera keyframe failed", err)
			}
			return
		}
		m.writeFrame(cam, key, probe, path, job.frame, now, latePreview)
		if pending == nil || !stream.inSync {
			return
		}
		stream.lastSN = pending.lastSN
		if pending.bytes != 0 {
			m.mu.Lock()
			active := cam.selectedH264 == stream
			m.mu.Unlock()
			if active {
				probe = nil
			}
			m.writeFrame(cam, key, probe, path, pending.next, pending.at, false)
			m.mu.Lock()
			if cam.selectedH264 == stream {
				cam.lastFrame = pending.at
				if pending.at.Sub(now) < minFrameInterval {
					cam.lastFrame = now.Add(minFrameInterval)
				}
			}
			m.mu.Unlock()
		}
		if pending.lost {
			stream.inSync = false
		}
	})
}

func (m *Manager) validateReplacement(frame Frame) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if frame.Codec == CodecH264 {
		decode := m.h264Decoder()
		if decode == nil {
			m.noH264Warning.Do(func() {
				m.logger.Warn("cannot verify an H.264 replacement without a supported libavcodec decoder, waiting for normal ROS 2 discovery")
			})
			return errors.New("H.264 decoder unavailable")
		}
		if !decode(frame.Data) {
			return errors.New("invalid H.264 keyframe")
		}
	} else if !camera.JPEGScansComplete(m.ctx, frame.Data, defaultHuffmanTables()) {
		return errors.New("invalid MJPEG data")
	}
	return nil
}
