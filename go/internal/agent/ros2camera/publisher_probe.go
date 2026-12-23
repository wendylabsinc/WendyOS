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
	limit := 1
	if probe != nil && frame.Codec == CodecH264 && cam.recovery != nil && cam.recovery.overlap != nil {
		// Each stream already holds later samples behind its own pending
		// keyframe. Both share the byte limit and the serial decoder.
		limit = 2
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
	cam.pendingChecks++
	m.probeBytes += sampleBytes
	m.mu.Unlock()
	m.wg.Go(func() {
		m.probeMu.Lock()
		err := m.validateReplacement(frame)
		m.probeMu.Unlock()
		cam.pumpMu.Lock()
		defer cam.pumpMu.Unlock()
		m.mu.Lock()
		cam.pendingChecks--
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
		if !current {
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
