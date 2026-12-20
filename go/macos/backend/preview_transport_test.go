package backend

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/test/bufconn"
)

// Keep the HTTP exchange inside the synctest clock, including connection reuse.
func thermalHTTPServer(t *testing.T, handler http.HandlerFunc) *bufconn.Listener {
	t.Helper()
	listener := bufconn.Listen(4096)
	server := &http.Server{Handler: handler}
	go func() {
		if err := server.Serve(listener); err != http.ErrServerClosed {
			t.Errorf("thermal HTTP server: %v", err)
		}
	}()
	t.Cleanup(func() { _ = server.Close() })
	return listener
}

func TestPreviewThermalFramesTunnelLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		listener := thermalHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"seq":%d}`, requests.Add(1))
		})
		// Cloud streams can keep using the dial context after the GET returns.
		streams := make(chan context.Context, 2)
		b, id := thermalPreviewFixture(t, "cloud", func(ctx context.Context, _ int) (net.Conn, error) {
			streams <- ctx
			return listener.DialContext(ctx)
		})
		assertThermalFrame(t, b, id, 1)
		first := <-streams
		synctest.Wait()
		if first.Err() != nil {
			t.Fatal("finishing a read canceled the reusable stream")
		}
		if _, err := b.PreviewCameras(id, "cloud://preview.test/second", true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if first.Err() == nil {
			t.Fatal("stream survived a device switch")
		}
		assertThermalFrame(t, b, id, 2)
		second := <-streams
		b.PreviewClose(id)
		synctest.Wait()
		if second.Err() == nil {
			t.Fatal("stream survived preview close")
		}
	})
}

func TestPreviewThermalFramesReconnectDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests, dials atomic.Int32
		listener := thermalHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
			seq := requests.Add(1)
			switch seq {
			case 1:
				w.Header().Set("Connection", "close")
			case 2:
				// The response gets its own budget after the slow reconnect.
				time.Sleep(4 * time.Second)
			case 3:
				// A reused socket still needs a deadline through the response body.
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(6 * time.Second):
				}
			}
			fmt.Fprintf(w, `{"seq":%d}`, seq)
		})
		b, id := thermalPreviewFixture(t, "cloud", func(ctx context.Context, _ int) (net.Conn, error) {
			if dials.Add(1) == 2 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(8 * time.Second):
				}
			}
			return listener.DialContext(ctx)
		})
		assertThermalFrame(t, b, id, 1)
		assertThermalFrame(t, b, id, 2)

		start := time.Now()
		if _, err := b.PreviewThermalFrames(id); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled response body returned %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(start); elapsed != 5*time.Second {
			t.Errorf("stalled response body took %v, want 5s", elapsed)
		}
		if got := dials.Load(); got != 2 {
			t.Errorf("three reads made %d dials, want two", got)
		}
	})
}

func TestPreviewThermalFramesCancelReconnect(t *testing.T) {
	for _, tt := range []struct {
		name    string
		wantErr error
		elapsed time.Duration
	}{
		{"timeout", context.DeadlineExceeded, 10 * time.Second},
		{"cancel", context.Canceled, time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests, dials atomic.Int32
				listener := thermalHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
					seq := requests.Add(1)
					if seq == 1 {
						w.Header().Set("Connection", "close")
					}
					fmt.Fprintf(w, `{"seq":%d}`, seq)
				})
				var stopped atomic.Bool
				b, id := thermalPreviewFixture(t, "cloud", func(ctx context.Context, _ int) (net.Conn, error) {
					if dials.Add(1) == 2 {
						select {
						case <-ctx.Done():
							stopped.Store(true)
							return nil, ctx.Err()
						case <-time.After(11 * time.Second):
						}
					}
					return listener.DialContext(ctx)
				})
				assertThermalFrame(t, b, id, 1)
				if tt.wantErr == context.Canceled {
					time.AfterFunc(time.Second, func() { b.PreviewCancel(id) })
				}
				start := time.Now()
				if _, err := b.PreviewThermalFrames(id); !errors.Is(err, tt.wantErr) {
					t.Errorf("reconnect returned %v, want %v", err, tt.wantErr)
				}
				if elapsed := time.Since(start); elapsed != tt.elapsed {
					t.Errorf("reconnect took %v, want %v", elapsed, tt.elapsed)
				}
				synctest.Wait()
				if !stopped.Load() {
					t.Error("reconnect dial outlived its read")
				}
				// A detached dial would succeed after 11s and send the stale GET.
				synctest.Sleep(12 * time.Second)
				if got := requests.Load(); got != 1 {
					t.Fatalf("server received %d requests, want only the first", got)
				}
				if tt.wantErr == context.DeadlineExceeded {
					assertThermalFrame(t, b, id, 2)
					assertThermalFrame(t, b, id, 3)
					if got := dials.Load(); got != 3 {
						t.Errorf("recovery made %d total dials, want three", got)
					}
				}
			})
		})
	}
}
