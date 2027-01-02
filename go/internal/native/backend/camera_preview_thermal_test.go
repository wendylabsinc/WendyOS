package backend

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPreviewThermalReaderBoundsAndRedirects(t *testing.T) {
	tests := []struct {
		name, body string
		code       int
		valid      bool
	}{
		{"valid", `{"sensors":[]}`, 200, true},
		{"malformed", `<html>error</html>`, 200, false},
		{"multiple sources", `{"sensors":[],"padding":"` + strings.Repeat("x", 262144) + `"}`, 200, true},
		{"oversized", `{"sensors":[],"padding":"` + strings.Repeat("x", 1_048_576) + `"}`, 200, false},
		{"failure", `{"sensors":[]}`, 503, false},
		{"redirect", ``, 302, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.code == 302 {
					w.Header().Set("Location", "/target")
				}
				if r.URL.Path == "/target" {
					t.Error("followed redirect")
				}
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			_, err := readPreviewThermal(context.Background(), server.URL)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v err=%v", tt.valid, err)
			}
		})
	}
}

func TestPreviewThermalReaderCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := readPreviewThermal(ctx, server.URL); err == nil {
		t.Fatal("cancelled read succeeded")
	}
}

func TestPreviewThermalReadSeparatesSetupFromDelivery(t *testing.T) {
	const wait = 50 * time.Millisecond
	const payload = `{"sensors":[],"SetupMillis":999999}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/frames" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		time.Sleep(wait)
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	b := previewFixture(t)
	id := b.PreviewCreate()
	defer b.PreviewClose(id)
	if _, err := b.PreviewCameras(id, "device", false); err != nil {
		t.Fatal(err)
	}
	b.preview(id).backend.conn.AppDialer = func(ctx context.Context, port uint16) (net.Conn, error) {
		if port != 8080 {
			t.Errorf("wrong port %d", port)
		}
		time.Sleep(wait)
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	started := time.Now()
	read, err := b.PreviewThermalRead(id)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started).Milliseconds()
	if string(read.Frames) != payload || read.SetupMillis < wait.Milliseconds() || elapsed-read.SetupMillis < wait.Milliseconds() {
		t.Fatalf("read=%+v elapsed=%d", read, elapsed)
	}
	legacy, err := b.PreviewThermalFrames(id)
	if err != nil || string(legacy) != payload {
		t.Fatalf("legacy reply %s, error %v", legacy, err)
	}
	b.PreviewCancel(id)
	if _, err := b.PreviewThermalRead(id); err == nil {
		t.Fatal("cancelled preview returned a snapshot")
	}
}
