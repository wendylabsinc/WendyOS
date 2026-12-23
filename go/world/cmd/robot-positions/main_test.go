package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
)

func TestRelayOnlyRetriesExplicitUnavailableRejection(t *testing.T) {
	code := "peer_position_unavailable"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
	}))
	defer server.Close()
	if err := relay(context.Background(), server.Client(), server.URL+"/api/peers", "token", "generation", robotspatial.Pair{}); !errors.Is(err, robotspatial.ErrUnavailable) {
		t.Fatal("explicit rejected stale packet did not request fresh acquisition", err)
	}
	code = "frame_mismatch"
	if err := relay(context.Background(), server.Client(), server.URL+"/api/peers", "token", "generation", robotspatial.Pair{}); err == nil || errors.Is(err, robotspatial.ErrUnavailable) {
		t.Fatal("invalid data treated as retryable", err)
	}
}

func TestCommissioningFileRefusesWritableSymlinkAndAmbiguousJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	for _, raw := range []string{`{"run_id":"a","run_id":"b"}`, `{"unknown":true}`, `{} {}`} {
		if e := os.WriteFile(path, []byte(raw), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := loadConfig(path); e == nil {
			t.Fatal("ambiguous configuration accepted")
		}
	}
	if e := os.WriteFile(path, []byte(`{}`), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(path, 0666); e != nil {
		t.Fatal(e)
	}
	if _, e := loadConfig(path); e == nil {
		t.Fatal("writable commissioning accepted")
	}
	if e := os.Chmod(path, 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(t.TempDir(), "link.json")
	if e := os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	if _, e := loadConfig(link); e == nil {
		t.Fatal("symlink commissioning accepted")
	}
}

func TestRelayPreservesOriginalPairAndRequiresExactLoopbackEndpoint(t *testing.T) {
	for _, raw := range []string{"http://example.com:8935/api/peers", "http://127.0.0.1:8935/api/start", "http://user@127.0.0.1:8935/api/peers", "http://127.0.0.1:8935/api/peers?generation=x"} {
		if relayEndpoint(raw) == nil {
			t.Fatal("unsafe relay endpoint accepted", raw)
		}
	}
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Method != http.MethodPost || r.URL.Path != "/api/peers" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("relay identity or route changed")
		}
		var body struct {
			Generation string            `json:"task_generation"`
			Pair       robotspatial.Pair `json:"pair"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Generation != "current-start" || body.Pair.Requester.Observation.CapturedUnixNS != 1700000000000000000 {
			t.Error("capture provenance changed")
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	var pair robotspatial.Pair
	pair.Requester.Observation.CapturedUnixNS = 1700000000000000000
	if err := relay(context.Background(), server.Client(), server.URL+"/api/peers", "test-token", "current-start", pair); err != nil || !called {
		t.Fatal(err)
	}
}
