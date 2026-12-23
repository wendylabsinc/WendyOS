package cloudaccess

import (
	"context"
	"crypto/mldsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// 429 and 5xx wait as Auth asks; the token stays saved. A transport error is
// not gated: the next command contacts Auth at once.
func TestRefreshBackoffOnlyWhenAuthIsBusy(t *testing.T) {
	t.Setenv("WENDY_SECRET_STORE", "file")
	var busy, dropped atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			dropped.Add(1)
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		busy.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	saved := &config.AuthConfig{CloudGRPC: "cloud.example:443", OAuthIssuer: server.URL, RefreshToken: "busy-1"}
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*saved}}); err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path  string
		calls *atomic.Int32
		want  int32
	}{{"/token", &busy, 1}, {"/drop", &dropped, 3}} {
		meta := &OIDCProviderMetadata{Issuer: server.URL, TokenEndpoint: server.URL + tc.path}
		for range 3 {
			_, err := RefreshOIDCToken(context.Background(), key, meta, saved, "wendy-cli", "busy-1", "")
			if err == nil || IsOIDCSignInRefused(err) {
				t.Fatalf("%s: err = %v, want a retryable failure", tc.path, err)
			}
		}
		if got := tc.calls.Load(); got != tc.want {
			t.Fatalf("%s: Auth contacted %d times, want %d", tc.path, got, tc.want)
		}
	}
	refreshGate.Lock()
	wait := time.Until(refreshGate.retry[server.URL+"/token busy-1"].at)
	refreshGate.Unlock()
	if wait < 100*time.Second {
		t.Fatalf("Retry-After: 120 not honoured, waiting %s", wait)
	}
	if saved.RefreshToken != "busy-1" {
		t.Fatal("a retryable failure removed the refresh token")
	}
}

func TestLoadOIDCTokenVerifierWrapsFetchFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	meta := &OIDCProviderMetadata{Issuer: server.URL, JWKSURI: server.URL + "/jwks"}
	_, err := LoadOIDCTokenVerifier(t.Context(), meta)
	if err == nil || !strings.HasPrefix(err.Error(), "fetching issuer signing keys: ") {
		t.Fatalf("unexpected JWKS diagnostic: %v", err)
	}
	var cause *url.Error
	if !errors.As(err, &cause) || cause.URL != meta.JWKSURI {
		t.Fatalf("missing wrapped JWKS request error: %v", err)
	}
}
