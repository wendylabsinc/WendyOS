package backend

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
)

func TestPreviewThermalFramesReusesCloudTunnel(t *testing.T) {
	const polls = 12
	var requests, dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/frames" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		seq := requests.Add(1)
		if seq == polls {
			w.Header().Set("Connection", "close")
		}
		fmt.Fprintf(w, `{"seq":%d}`, seq)
	}))
	defer server.Close()

	b := previewFixture(t)
	var refuse atomic.Bool
	denied := errors.New("too many relay offers")
	connect := b.connectTarget
	b.connectTarget = func(ctx context.Context, selector string) (*grpcclient.AgentConnection, liteConnection, error) {
		conn, lite, err := connect(ctx, selector)
		if err != nil {
			return nil, nil, err
		}
		conn.IsCloudV2 = true
		conn.RegistryDialer = func(ctx context.Context, port int) (net.Conn, error) {
			dials.Add(1)
			if port != 8080 {
				return nil, fmt.Errorf("unexpected app port %d", port)
			}
			if refuse.Load() {
				return nil, denied
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}
		return conn, lite, nil
	}
	id := b.PreviewCreate()
	defer b.PreviewClose(id)
	if _, err := b.PreviewCameras(id, "cloud://preview.test/device", true); err != nil {
		t.Fatal(err)
	}
	read := func(seq int) {
		t.Helper()
		body, err := b.PreviewThermalFrames(id)
		if err != nil || string(body) != fmt.Sprintf(`{"seq":%d}`, seq) {
			t.Fatalf("read %d got %q, %v", seq, body, err)
		}
	}
	read(1)
	// New offers are refused, but the live HTTP connection can still serve fresh data.
	refuse.Store(true)
	for seq := 2; seq <= polls; seq++ {
		read(seq)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("%d polls made %d dials, want one initial probe and one HTTP connection", polls, got)
	}
	if _, err := b.PreviewOpenApp(id, "dev.wendy.thermal-viewer"); !errors.Is(err, denied) {
		t.Fatalf("explicit open did not report the refused probe: %v", err)
	}
	// The server closed the connection on the last response. A real failure
	// must reach the caller, and the next poll must be able to reconnect.
	if _, err := b.PreviewThermalFrames(id); err == nil {
		t.Fatal("read succeeded through a closed connection with new dials refused")
	}
	refuse.Store(false)
	read(polls + 1)

	// Another device advertising the same port needs its own admission check.
	refuse.Store(true)
	if _, err := b.PreviewCameras(id, "cloud://preview.test/other", true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.PreviewThermalFrames(id); !errors.Is(err, denied) {
		t.Fatalf("first read on another device did not report the refused probe: %v", err)
	}
}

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
