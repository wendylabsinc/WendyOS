package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const thermalViewerApp = "dev.wendy.thermal-viewer"

// PreviewThermalFrames reads the paired thermal channels over the session's
// app forward for mesh and Cloud, or directly over HTTP on the LAN. Callers
// cannot supply a URL, port, app identity or redirect target.
func (b *Backend) PreviewThermalFrames(id uint64) (json.RawMessage, error) {
	p := b.preview(id)
	if p == nil {
		return nil, errors.New("camera preview is closed")
	}
	endpoint, err := p.openApp(thermalViewerApp, previewAccess)
	if err != nil {
		return nil, err
	}
	address := strings.TrimRight(endpoint.url, "/") + "/api/frames"
	return readPreviewThermal(p.ctx, address, endpoint.transport)
}

func readPreviewThermal(parent context.Context, address string, transport http.RoundTripper) (json.RawMessage, error) {
	var ctx context.Context
	var cancel context.CancelFunc
	if transport != nil {
		ctx, cancel = previewRequestContext(parent)
	} else {
		ctx, cancel = context.WithTimeout(parent, 5*time.Second)
	}
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		// Only the tunnel uses a synthetic loopback URL. Keep the actual
		// device address in direct LAN errors.
		var requestErr *url.Error
		if transport != nil && errors.As(err, &requestErr) {
			return nil, appOpenError(thermalViewerApp, req.URL.Port(), requestErr.Err)
		}
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("thermal viewer returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1_048_577))
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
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
