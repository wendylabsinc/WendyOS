package backend

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/hardware"
	"time"
)

// PreviewSensorPairings reads saved source names over the preview's connection.
// It neither scans the network nor changes the interactive device or pairings.
func (b *Backend) PreviewSensorPairings(id uint64) (hardware.Pairings, error) {
	p := b.preview(id)
	if p == nil {
		return hardware.Pairings{}, errors.New("camera preview is closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return hardware.Pairings{}, err
	}
	ctx, conn, done, err := p.backend.deviceRPC(p.backend.session)
	if err != nil {
		return hardware.Pairings{}, err
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return hardware.SavedSensors(ctx, conn.SensorPairingService)
}
