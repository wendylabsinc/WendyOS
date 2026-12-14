package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreviewDetectionsReaderBoundsAndRedirects(t *testing.T) {
	const valid = `{"api_version":1,"cameras":[]}`
	padded := func(n int) string { return valid + strings.Repeat(" ", n-len(valid)) }
	tests := []struct {
		name, body string
		code       int
		valid      bool
	}{
		{"valid", valid, 200, true},
		{"malformed", `<html>error</html>`, 200, false},
		{"at the limit", padded(65_536), 200, true},
		{"over the limit", padded(65_537), 200, false},
		{"failure", valid, 503, false},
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
			_, err := readPreviewDetections(context.Background(), server.URL)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v err=%v", tt.valid, err)
			}
		})
	}
}

func TestPreviewDetectionsReaderCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := readPreviewDetections(ctx, server.URL); err == nil {
		t.Fatal("cancelled read succeeded")
	}
}

func TestPreviewAppAddressOpensOnceForGoodReads(t *testing.T) {
	var a previewAppAddress
	opens := 0
	open := func() (string, error) { opens++; return "http://board/", nil }
	var got []string
	read := func(address string) (json.RawMessage, error) {
		got = append(got, address)
		return json.RawMessage(`{}`), nil
	}
	for i := 0; i < 2; i++ {
		if _, err := a.read(open, read); err != nil {
			t.Fatal(err)
		}
	}
	if opens != 1 {
		t.Fatalf("opens=%d", opens)
	}
	if len(got) != 2 || got[0] != "http://board/" || got[1] != "http://board/" {
		t.Fatalf("read addresses %v", got)
	}
}

func TestPreviewAppAddressOpensAgainAfterAFailedRead(t *testing.T) {
	var a previewAppAddress
	opens := 0
	open := func() (string, error) { opens++; return "http://board/", nil }
	failure := errors.New("read failed")
	if _, err := a.read(open, func(string) (json.RawMessage, error) { return nil, failure }); err != failure {
		t.Fatalf("err=%v", err)
	}
	if _, err := a.read(open, func(string) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }); err != nil {
		t.Fatal(err)
	}
	if opens != 2 {
		t.Fatalf("opens=%d", opens)
	}
}

func TestPreviewAppAddressRemembersNothingWhenOpenFails(t *testing.T) {
	var a previewAppAddress
	opens := 0
	failure := errors.New("open failed")
	open := func() (string, error) { opens++; return "", failure }
	read := func(string) (json.RawMessage, error) {
		t.Error("read called after a failed open")
		return nil, nil
	}
	for i := 0; i < 2; i++ {
		if _, err := a.read(open, read); err != failure {
			t.Fatalf("err=%v", err)
		}
	}
	if opens != 2 {
		t.Fatalf("opens=%d", opens)
	}
}

func TestPreviewDetectionsOnAClosedHandle(t *testing.T) {
	_, err := New().PreviewDetections(7)
	if err == nil || err.Error() != "camera preview is closed" {
		t.Fatalf("err=%v", err)
	}
}

func TestPreviewDetectionsAsksTheRouteAndStopsWhenCancelled(t *testing.T) {
	const valid = `{"api_version":1,"cameras":[]}`
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(valid))
	}))
	defer server.Close()
	b := New()
	id := b.PreviewCreate()
	if id == 0 {
		t.Fatal("PreviewCreate returned 0")
	}
	defer b.PreviewClose(id)
	p := b.preview(id)
	p.detections.mu.Lock()
	p.detections.value = server.URL + "/"
	p.detections.mu.Unlock()

	data, err := b.PreviewDetections(id)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != valid {
		t.Fatalf("data=%s", data)
	}
	mu.Lock()
	seen := append([]string(nil), paths...)
	mu.Unlock()
	if len(seen) != 1 || seen[0] != "/api/detections" {
		t.Fatalf("paths=%v", seen)
	}

	b.PreviewCancel(id)
	start := time.Now()
	if _, err := b.PreviewDetections(id); err == nil {
		t.Fatal("a read after PreviewCancel succeeded")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("a read after PreviewCancel took %v", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 {
		t.Fatalf("a read after PreviewCancel reached the server: %v", paths)
	}
}
