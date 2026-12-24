package browserauth

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"net/http"
	"testing"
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
