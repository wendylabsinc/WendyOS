package browserauth

import (
	"net/http"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type renewalTransport struct {
	do func(*http.Request) (*http.Response, error)
}

func (t renewalTransport) RoundTrip(req *http.Request) (*http.Response, error) { return t.do(req) }
func TestRenewExportedPersistsEverySpentHandle(t *testing.T) {
	s, calls := setup(t, nil)
	if _, err := s.Complete(t.Context(), "valid-code", s.state, testIssuer); err != nil {
		t.Fatal(err)
	}
	// Exercise the public renewal entry point using the same DPoP, PKI and JWKS
	// fixture as the browser login. The fixture accepts a refresh token only once.
	transport := http.DefaultTransport
	http.DefaultTransport = renewalTransport{s.Client.Do}
	t.Cleanup(func() { http.DefaultTransport = transport })
	cfg := s.settings()
	a := config.AuthConfig{OAuthIssuer: testIssuer, OAuthClientID: cfg.ClientID, OAuthResource: cfg.CloudResource, CloudGRPC: cfg.CloudGRPC, PKIEndpoint: cfg.IdentityEndpoint, PKIResource: cfg.IdentityResource, DPoPPrivateKey: s.privatePEM, Certificates: []config.CertificateInfo{s.certificate}, RefreshToken: s.tokens.Refresh, APIKey: s.tokens.Access}
	initial := *calls
	var checkpoints []string
	err := RenewExported(t.Context(), &a, true, func() error { checkpoints = append(checkpoints, a.RefreshToken); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if *calls != initial+2 || len(checkpoints) != 4 || checkpoints[0] != checkpoints[1] || checkpoints[1] == checkpoints[2] || checkpoints[2] != checkpoints[3] || a.APIKey == "" || a.OAuthExpiresAt == "" {
		t.Fatal("PKI and Cloud token exchanges must checkpoint the spent handle before persisting their results")
	}
	if err = RenewExported(t.Context(), &a, false, func() error { return nil }); err != nil || *calls != initial+3 {
		t.Fatal("could not renew the persisted session", err)
	}
}
