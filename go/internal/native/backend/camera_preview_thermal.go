package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PreviewThermalFrames reads the paired thermal channels from the address
// PreviewOpenApp returns: the app forward for mesh and Cloud connections,
// plain HTTP to the device for a direct LAN connection. Callers cannot supply
// a URL, port, app identity or redirect target.
func (b *Backend) PreviewThermalFrames(id uint64) (json.RawMessage, error) {
	read, err := b.PreviewThermalRead(id)
	return read.Frames, err
}

// ThermalRead keeps local timing separate from untrusted viewer JSON.
type ThermalRead struct {
	Frames      json.RawMessage
	SetupMillis int64
}

// PreviewThermalRead measures only setup that completes before the frame
// request starts. The caller still accounts for transport and delivery time.
func (b *Backend) PreviewThermalRead(id uint64) (ThermalRead, error) {
	p := b.preview(id)
	if p == nil {
		return ThermalRead{}, errors.New("camera preview is closed")
	}
	started := time.Now()
	address, err := b.PreviewOpenApp(id, "dev.wendy.thermal-viewer")
	if err != nil {
		return ThermalRead{}, err
	}
	setup := time.Since(started).Milliseconds()
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	frames, err := readPreviewThermal(ctx, strings.TrimRight(address, "/")+"/api/frames")
	if err != nil {
		return ThermalRead{}, err
	}
	return ThermalRead{Frames: frames, SetupMillis: setup}, nil
}

func readPreviewThermal(ctx context.Context, address string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("thermal viewer returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1_048_577))
	if err != nil {
		return nil, err
	}
	if len(data) > 1_048_576 {
		return nil, errors.New("thermal response exceeds 1 MiB")
	}
	if !json.Valid(data) {
		return nil, errors.New("thermal viewer returned invalid JSON")
	}
	return data, nil
}
