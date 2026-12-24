package backend

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/hardware"
	"time"
)

type SensorTemperature = hardware.SensorTemperature

// SensorTemperature takes one fresh sample over the current authenticated
// WendyCom connection. Each bounded read releases its subscription before
// returning; it owns no producer or listener after its view disappears.
func (b *Backend) SensorTemperature(session uint64) (SensorTemperature, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return SensorTemperature{}, errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return SensorTemperature{}, err
	}
	if b.lite == nil {
		return SensorTemperature{}, errors.New("select a Wendy Lite SensorLink source")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return hardware.ReadSensorTemperature(ctx, b.lite)
}
