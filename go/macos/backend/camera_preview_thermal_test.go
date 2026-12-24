package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func thermalPreviewFixture(t *testing.T, transport string, dial func(context.Context, int) (net.Conn, error)) (*Backend, uint64) {
	t.Helper()
	b := previewFixture(t)
	connect := b.connectTarget
	b.connectTarget = func(ctx context.Context, selector string) (*grpcclient.AgentConnection, liteConnection, error) {
		conn, lite, err := connect(ctx, selector)
		if err != nil {
			return nil, nil, err
		}
		if transport == "cloud" {
			conn.IsCloudV2 = true
			conn.RegistryDialer = dial
		} else {
			conn.AppDialer = func(ctx context.Context, port uint16) (net.Conn, error) {
				return dial(ctx, int(port))
			}
			conn.RegistryDialer = func(context.Context, int) (net.Conn, error) {
				t.Error("mesh preview used the registry transport")
				return nil, net.ErrClosed
			}
		}
		return conn, lite, nil
	}
	id := b.PreviewCreate()
	t.Cleanup(func() { b.PreviewClose(id) })
	if _, err := b.PreviewCameras(id, transport+"://preview.test/device", true); err != nil {
		t.Fatal(err)
	}
	return b, id
}

func assertThermalFrame(t *testing.T, b *Backend, id uint64, seq int) {
	t.Helper()
	body, err := b.PreviewThermalFrames(id)
	if err != nil || string(body) != fmt.Sprintf(`{"seq":%d}`, seq) {
		t.Fatalf("read %d got %q, %v", seq, body, err)
	}
}

func TestPreviewThermalFramesReusesCloudTunnel(t *testing.T) {
	testPreviewThermalFrames(t, "cloud", status.Error(codes.Unauthenticated, "sign in again"))
}

func TestPreviewThermalFramesReusesMeshTunnel(t *testing.T) {
	testPreviewThermalFrames(t, "mesh", status.Error(codes.PermissionDenied, "app port is not published"))
}

func testPreviewThermalFrames(t *testing.T, transport string, denied error) {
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
	t.Cleanup(server.Close)

	var refuse atomic.Bool
	b, id := thermalPreviewFixture(t, transport, func(ctx context.Context, port int) (net.Conn, error) {
		dials.Add(1)
		if port != 8080 {
			return nil, fmt.Errorf("unexpected app port %d", port)
		}
		if refuse.Load() {
			return nil, denied
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	})
	assertThermalFrame(t, b, id, 1)
	// Refuse new dials while the live HTTP connection serves fresh frames.
	refuse.Store(true)
	for seq := 2; seq <= polls; seq++ {
		assertThermalFrame(t, b, id, seq)
	}
	if got := dials.Load(); got != 1 {
		t.Errorf("%d polls made %d dials, want one HTTP connection", polls, got)
	}
	// The last response closed the connection. Preserve the dialer's refusal
	// on reconnect so the UI can explain what the user needs to do.
	checkRefusal := func(err error) {
		t.Helper()
		want := "cannot open dev.wendy.thermal-viewer on the selected device's port 8080: " + denied.Error()
		if !errors.Is(err, denied) || status.Code(err) != status.Code(denied) || err.Error() != want {
			t.Errorf("got %v, want %q with the original refusal", err, want)
		}
	}
	_, err := b.PreviewThermalFrames(id)
	checkRefusal(err)
	refuse.Store(false)
	assertThermalFrame(t, b, id, polls+1)

	// Explicit browser opens must probe even an existing loopback listener.
	const app = "dev.wendy.thermal-viewer"
	if address, err := b.PreviewOpenApp(id, app); err != nil || address == "" {
		t.Fatalf("first browser open returned %q, %v", address, err)
	}
	refuse.Store(true)
	address, err := b.PreviewOpenApp(id, app)
	if address != "" {
		t.Fatalf("refused browser open returned %q", address)
	}
	checkRefusal(err)
	assertThermalFrame(t, b, id, polls+2)

	// Another device advertising the same port needs its own connection.
	if _, err := b.PreviewCameras(id, transport+"://preview.test/other", true); err != nil {
		t.Fatal(err)
	}
	_, err = b.PreviewThermalFrames(id)
	checkRefusal(err)
}

type thermalResponse struct{ body io.ReadCloser }

func (r thermalResponse) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: r.body}, nil
}

func TestPreviewThermalReaderCompletionAtCancellation(t *testing.T) {
	const frame = `{"seq":1}`
	for _, tt := range []struct {
		name           string
		cause, readErr error
	}{
		{"complete at deadline", context.DeadlineExceeded, nil},
		{"complete at cancellation", context.Canceled, nil},
		{"interrupted at deadline", context.DeadlineExceeded, io.ErrUnexpectedEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			reader, writer := io.Pipe()
			go func() {
				// Write blocks until ReadAll receives every byte. Cancel
				// before it sees the final EOF or a real read failure.
				_, _ = io.WriteString(writer, frame)
				cancel(tt.cause)
				_ = writer.CloseWithError(tt.readErr)
			}()
			got, err := readPreviewThermal(ctx, "http://preview.test/api/frames", thermalResponse{reader})
			if tt.readErr != nil {
				if got != nil || !errors.Is(err, tt.cause) {
					t.Fatalf("interrupted read returned %q, %v, want %v", got, err, tt.cause)
				}
			} else if err != nil || string(got) != frame {
				t.Fatalf("complete read returned %q, %v, want %s", got, err, frame)
			}
		})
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
			_, err := readPreviewThermal(context.Background(), server.URL, nil)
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
	_, err := readPreviewThermal(ctx, server.URL, nil)
	var requestErr *url.Error
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &requestErr) || requestErr.URL != server.URL {
		t.Fatalf("direct LAN timeout lost the device address or deadline: %v", err)
	}
}
