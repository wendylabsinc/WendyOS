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

// A partial JPEG can still have an end marker. Validate off the shared DDS
// reader, one scan at a time. Simultaneous restarts can each have a
// picture in flight, up to the RTPS fragment budget across the manager.
// Count the backing sample, not just the JPEG subslice.
func (m *Manager) checkReplacementJPEG(cam *cameraState, key writerKey, probe *publisherTrial, path string, frame Frame, now time.Time, sampleBytes int) {
	m.mu.Lock()
	const maxPending = 64 << 20
	if cam.checkingJPEG || sampleBytes > maxPending-m.jpegBytes || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	cam.checkingJPEG = true
	m.jpegBytes += sampleBytes
	m.mu.Unlock()
	m.wg.Go(func() {
		m.jpegMu.Lock()
		complete := camera.JPEGScansComplete(m.ctx, frame.Data, defaultHuffmanTables())
		m.jpegMu.Unlock()
		cam.pumpMu.Lock()
		defer cam.pumpMu.Unlock()
		m.mu.Lock()
		cam.checkingJPEG = false
		m.jpegBytes -= sampleBytes
		current := cam.recovery != nil && cam.recovery.candidate == probe
		m.mu.Unlock()
		if !current {
			return
		}
		if !complete {
			m.rejectProbeFrame(cam, key, errors.New("invalid MJPEG data"))
			return
		}
		m.writeFrame(cam, key, probe, path, frame, now)
	})
}
