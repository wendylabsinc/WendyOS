package services

import (
	"encoding/json"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

// A recording_audio request occupies a dedicated connection. Each framed
// JSON header is followed by byte_size raw, mono, 48 kHz S16LE samples.
// Reconnecting never replays older samples or starts a capture device.
func (m *AppDataSocketManager) serveRecordingAudio(c net.Conn, grant *data.RecordingAudioGrant, payload []byte) {
	var req struct {
		Version  int    `json:"version"`
		Campaign string `json:"campaign"`
		Revision string `json:"campaign_revision"`
		SourceID string `json:"source_id"`
	}
	if json.Unmarshal(payload, &req) != nil || req.Version != 1 {
		_ = writeDataFrame(c, dataAck{Version: 1, State: "rejected", Error: "invalid recording-audio request"})
		return
	}
	reader, err := grant.Subscribe(req.Campaign, req.Revision, req.SourceID)
	if err != nil {
		_ = writeDataFrame(c, dataAck{Version: 1, State: "rejected", Error: err.Error()})
		return
	}
	defer reader.Close()
	idle := time.NewTimer(5 * time.Second)
	defer idle.Stop()
	for {
		select {
		case <-reader.Done:
			return
		case <-m.ctx.Done():
			return
		case <-idle.C:
			return
		case frame := <-reader.Frames():
			// Revocation also invalidates frames already buffered.
			select {
			case <-reader.Done:
				return
			default:
			}
			if c.SetWriteDeadline(time.Now().Add(time.Second)) != nil || writeDataFrame(c, frame) != nil {
				return
			}
			if n, err := c.Write(frame.PCM); err != nil || n != frame.ByteSize {
				return
			}
			reader.Delivered(frame)
			idle.Reset(5 * time.Second)
		}
	}
}
