package twin

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A client joining a live room must get the latest observation immediately.
// A repeated snapshot is common when the camera is slower than the HTTP feed.
func TestRoomFramesStream(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	saved, err = store.Put(saved)
	if err != nil {
		t.Fatal(err)
	}
	id := saved.Site.ID
	frame := id + "/" + saved.Site.ModelRevision
	digest := fmt.Sprintf("%x", sha256.Sum256(saved.Model))
	at := float64(time.Now().UnixMicro())/1e6 - 1
	makeFrame := func(seq int, source, run, hash string) string {
		return fmt.Sprintf("{\n  \"frame\": %q,\"room_sha256\":%q, \"status\":\"observing\",\"camera\":\"camera-02\",\"source\":%q,\"run_id\":%q,\"sequence\":%d,\"captured_at\":%f,\"expires_at\":%f,\"preview\":\"data:image/jpeg;base64,/9j/2Q==\"\n}", frame, hash, source, run, seq, at+float64(seq)*.01, at+8)
	}
	for _, tc := range []struct{ name, invalid string }{
		{"run changed", makeFrame(4, "paired", "other", digest)},
		{"source changed", makeFrame(4, "other", "run", digest)},
		{"mesh changed", makeFrame(4, "paired", "run", strings.Repeat("a", 64))},
		{"sequence moved backwards", makeFrame(2, "paired", "run", digest)},
		{"future capture", makeFrame(90000, "paired", "run", digest)},
		{"source stopped", `{"status":"unavailable"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/camera/frame" {
					t.Errorf("worker request to %s", r.URL.Path)
				}
				switch reads.Add(1) {
				case 1, 2:
					fmt.Fprint(w, makeFrame(0, "paired", "run", digest))
				case 3:
					fmt.Fprint(w, makeFrame(3, "paired", "run", digest))
				default:
					fmt.Fprint(w, tc.invalid)
				}
			}))
			defer worker.Close()
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/rooms/{id}/localization/{reading}", (&Server{Store: store}).roomPoseHandler(worker.URL))
			server := httptest.NewUnstartedServer(mux)
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/v1/rooms/"+id+"/localization/frames", nil)
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.ProtoMajor != 2 || res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatalf("first response: %s %s", res.Status, res.Header)
			}
			buf := bufio.NewReader(res.Body)
			for _, expected := range []int64{0, 3} {
				line, err := buf.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				var row roomCameraFrame
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || json.Unmarshal([]byte(data), &row) != nil || row.Sequence == nil || *row.Sequence != expected {
					t.Fatalf("unexpected event: %q", line)
				}
				if sep, err := buf.ReadString('\n'); err != nil || sep != "\n" {
					t.Fatalf("incomplete event: %q %v", sep, err)
				}
			}
			if tail, err := buf.ReadString('\n'); err != io.EOF || tail != "" {
				t.Fatalf("invalid frame emitted: %q %v", tail, err)
			}
		})
	}
}
