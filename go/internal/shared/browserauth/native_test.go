package browserauth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

func TestNativeSnapshotRenewsAndKeepsStoragePrivate(t *testing.T) {
	s, calls := setup(t, nil)
	m := &memoryStore{}
	s.Store = m
	p, err := s.Complete(t.Context(), "valid-code", s.state, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	previous, tenant, err := s.NativeSnapshot(t.Context())
	if err != nil || tenant != p.Tenant || previous.Certificates[0].TenantUUID() != tenant || previous.APIKey == "" || previous.RefreshToken != "" || previous.OAuthIssuer != testIssuer {
		t.Fatalf("snapshot mismatch: %v", err)
	}
	previous.Certificates[0].PemCertificate = ""
	s.profile.Expires = ""
	fresh, _, err := s.NativeSnapshot(t.Context())
	if err != nil || *calls != 4 || fresh.Certificates[0].PemCertificate == "" || fresh.APIKey == "" || fresh.RefreshToken != "" {
		t.Fatalf("refresh failure: %v", err)
	}
	next := &Session{Client: s.Client, Store: m}
	if _, err := next.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if next.tokens.Refresh != s.tokens.Refresh || next.profile.Tenant != tenant {
		t.Fatal("rotation not persisted")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := s.NativeSnapshot(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.profile.Expires = ""
	s.Client = doerFunc(func(*http.Request) (*http.Response, error) {
		return reply(400, map[string]string{"error": "invalid_grant"}), nil
	})
	if _, _, err := s.NativeSnapshot(t.Context()); failure.Describe(err).Remedy != failure.SignIn {
		t.Fatalf("revoked token must require sign-in: %v", err)
	}
}

func TestNativeRestoreRetriesInterruptedRenewalWithoutAnotherLogin(t *testing.T) {
	ctx := t.Context()
	s, calls := setupLogin(t, nil, func(s *Session) (string, error) {
		return s.Begin(ctx, "", "", "https://viewer.example.invalid/auth/callback")
	})
	store := &memoryStore{}
	s.Store = store
	profile, err := s.Complete(ctx, "valid-code", s.state, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	s.profile.Expires = ""
	if err := s.saveLocked(); err != nil {
		t.Fatal(err)
	}
	before, exchanges := bytes.Clone(store.raw), *calls
	offline := errors.New("network unavailable")
	next := &Session{Store: store, Client: doerFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == testIssuer+"/oauth2/token" {
			return nil, offline
		}
		return s.Client.Do(r)
	})}
	if _, err := next.Restore(ctx); !errors.Is(err, offline) || failure.Describe(err).Remedy == failure.SignIn {
		t.Fatalf("interrupted renewal should be retryable: %v", err)
	}
	if !bytes.Equal(before, store.raw) || next.profile.Tenant != "" {
		t.Fatal("failed restore changed the saved login or exposed a stale profile")
	}

	next.Client = s.Client
	got, err := next.Restore(ctx)
	if err != nil || got == nil || got.Tenant != profile.Tenant || *calls != exchanges+1 {
		t.Fatalf("restore should resume using a single refresh: %v", err)
	}
	restarted := &Session{Store: store, Client: s.Client}
	if _, err := restarted.Restore(ctx); err != nil || *calls != exchanges+1 || restarted.tokens.Refresh != next.tokens.Refresh {
		t.Fatalf("rotated session should survive restart without a second refresh: %v", err)
	}
}
