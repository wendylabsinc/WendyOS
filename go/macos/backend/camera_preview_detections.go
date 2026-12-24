package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	previewDetectionsApp     = "dev.wendy.ccr-vision"
	previewDetectionsRoute   = "api/detections"
	previewDetectionsLimit   = 65_536
	previewDetectionsTimeout = 2 * time.Second
)

// previewAppAddress remembers the address an app was opened at until a read from it fails.
type previewAppAddress struct {
	mu    sync.Mutex
	value string
}

// read opens the app only when no address is remembered, and forgets the address when read fails.
// The mutex guards value only; it is not held while open or read run.
func (a *previewAppAddress) read(open func() (string, error), read func(address string) (json.RawMessage, error)) (json.RawMessage, error) {
	a.mu.Lock()
	address := a.value
	a.mu.Unlock()
	if address == "" {
		var err error
		if address, err = open(); err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.value = address
		a.mu.Unlock()
	}
	data, err := read(address)
	if err != nil {
		a.mu.Lock()
		if a.value == address {
			a.value = ""
		}
		a.mu.Unlock()
		return nil, err
	}
	return data, nil
}

// PreviewDetections reads ccr-vision's detections from the address
// PreviewOpenApp returns. Callers cannot supply a URL, port, app identity or
// route.
func (b *Backend) PreviewDetections(id uint64) (json.RawMessage, error) {
	p := b.preview(id)
	if p == nil {
		return nil, errors.New("camera preview is closed")
	}
	return p.detections.read(
		func() (string, error) { return b.PreviewOpenApp(id, previewDetectionsApp) },
		func(address string) (json.RawMessage, error) {
			ctx, cancel := context.WithTimeout(p.ctx, previewDetectionsTimeout)
			defer cancel()
			return readPreviewDetections(ctx, strings.TrimRight(address, "/")+"/"+previewDetectionsRoute)
		})
}

func readPreviewDetections(ctx context.Context, address string) (json.RawMessage, error) {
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
		return nil, fmt.Errorf("detections returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, previewDetectionsLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > previewDetectionsLimit {
		return nil, errors.New("detections response exceeds 64 KiB")
	}
	if !json.Valid(data) {
		return nil, errors.New("detections returned invalid JSON")
	}
	return data, nil
}
