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

// A complete header is no guarantee of a picture. Check one compressed
// replacement at a time off the DDS reader. A damaged picture on one
// H.264 trial must not discard the only keyframe on the other one.
func (m *Manager) checkReplacement(cam *cameraState, key writerKey, probe *publisherTrial, path string, frame Frame, now time.Time, sampleBytes int) {
	m.mu.Lock()
	// Only H.264 can have multiple independent keyframes to check.
	// Each writer holds its own following samples behind stream.pending.
	// Count the selected writer too when it has to regain sync on reopen.
	// All checks share the byte limit and the serial decoder.
	limit := 1
	if r := cam.recovery; frame.Codec == CodecH264 && r != nil && r.candidate != nil {
		if cam.recoveredH264 != nil {
			limit++
		}
		if r.overlap != nil {
			limit++
		}
	}
	if cam.pendingChecks >= limit || sampleBytes > maxProbeBytes-m.probeBytes || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	var stream *h264Probe
	if frame.Codec == CodecH264 {
		stream = cam.recoveredH264
		if probe != nil {
			stream = &probe.h264
		}
		stream.pending = &h264Pending{}
	}
	if cam.checksDone == nil {
		cam.checksDone = make(chan struct{})
	}
	done := cam.checksDone
	cam.pendingChecks++
	m.probeBytes += sampleBytes
	m.mu.Unlock()
	m.wg.Go(func() {
		// Queued checks can release their buffers on shutdown without
		// waiting for a native decoder call on another camera to return.
		var err error
		select {
		case m.probeSlot <- struct{}{}:
			err = m.validateReplacement(frame)
			<-m.probeSlot
		case <-done:
			// A released subscription cannot deliver a picture.
		case <-m.ctx.Done():
			err = m.ctx.Err()
		}
		cam.pumpMu.Lock()
		defer cam.pumpMu.Unlock()
		m.mu.Lock()
		subscribed := cam.checksDone == done
		if subscribed {
			cam.pendingChecks--
		}
		m.probeBytes -= sampleBytes
		var pending *h264Pending
		if stream != nil {
			pending, stream.pending = stream.pending, nil
			m.probeBytes -= pending.bytes
		}
		current := cam.recovery.trial(key.guid) == probe
		if probe == nil {
			// Reopening a recovered stream uses the same first-picture check.
			current = stream != nil && cam.recoveredH264 == stream
		}
		m.mu.Unlock()
		if !subscribed || !current {
			return
		}
		if err != nil {
			if probe != nil {
				m.rejectProbeFrame(cam, key, err)
			} else {
				m.logCameraErrorOnce(cam, "decoding ROS 2 camera keyframe failed", err)
			}
			return
		}
		m.writeFrame(cam, key, probe, path, frame, now)
		if pending == nil || !stream.inSync {
			return
		}
		if pending.bytes != 0 {
			m.writeFrame(cam, key, nil, path, pending.next, pending.at)
			m.mu.Lock()
			if cam.recoveredH264 == stream {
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
