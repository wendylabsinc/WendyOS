package browserlogin

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
)

func TestPKCEVerifierProducesS256Challenge(t *testing.T) {
	verifier, challenge, err := newPKCEVerifier()
	if err != nil {
		t.Fatalf("newPKCEVerifier: %v", err)
	}
	// RFC 7636 §4.1: 43–128 characters.
	if len(verifier) < 43 || len(verifier) > 128 {
		t.Fatalf("verifier length %d outside RFC 7636 range", len(verifier))
	}
	sum := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != want {
		t.Fatalf("challenge = %q, want %q", challenge, want)
	}
	if strings.ContainsAny(challenge, "+/=") {
		t.Fatalf("challenge %q is not base64url without padding", challenge)
	}
}

func TestOIDCCallbackUsesStaticPort8765(t *testing.T) {
	if oidcCallbackAddr != "127.0.0.1:8765" {
		t.Fatalf("callback address = %q, want 127.0.0.1:8765", oidcCallbackAddr)
	}
	if RedirectURI != "http://127.0.0.1:8765/callback" {
		t.Fatalf("redirect URI = %q, want http://127.0.0.1:8765/callback", RedirectURI)
	}
}

// Regression: wendy-auth parses the authorize query strictly, so a space
// encoded as "+" (what url.Values.Encode produces) arrives as a literal plus
// and the request is rejected with invalid_scope. Verified against a live
// realm: "openid+email" fails, "openid%20email" succeeds.
func TestBuildAuthorizeURLPercentEncodesScopeSpaces(t *testing.T) {
	meta := &cloudaccess.OIDCProviderMetadata{AuthorizationEndpoint: "https://auth.example/realms/x/authorize"}
	got, err := buildAuthorizeURL(meta, "wendy-cli", "http://127.0.0.1:8765/callback", "chal", "state", "nonce", DefaultDevCloudResource, "")
	if err != nil {
		t.Fatalf("buildAuthorizeURL: %v", err)
	}
	if strings.Contains(got, "+") {
		t.Fatalf("query contains a raw '+', which the server reads literally:\n%s", got)
	}
	if !strings.Contains(got, "scope=openid%20email%20profile%20groups") {
		t.Fatalf("scope not percent-encoded with %%20:\n%s", got)
	}
	// The parsed form must still round-trip to real spaces.
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parsing built URL: %v", err)
	}
	if s := u.Query().Get("scope"); s != oidcScopes {
		t.Fatalf("scope round-trip = %q, want %q", s, oidcScopes)
	}
	if got := u.Query().Get("nonce"); got != "nonce" {
		t.Fatalf("nonce = %q, want nonce", got)
	}
}

func TestEffectiveLoginIssuerNamesCallbackMismatch(t *testing.T) {
	_, err := effectiveLoginIssuer("", "https://auth.wendy.dev", "https://auth.wendy.dev/realms/system")
	if err == nil || !strings.HasPrefix(err.Error(), "callback issuer mismatch: ") {
		t.Fatalf("err = %v, want a callback issuer mismatch", err)
	}
}

func TestBuildAuthorizeURLLoginHint(t *testing.T) {
	meta := &cloudaccess.OIDCProviderMetadata{AuthorizationEndpoint: "https://auth.example/authorize"}
	for _, hint := range []string{"", "wendy+a@example.com"} {
		got, err := buildAuthorizeURL(meta, "wendy-cli", "http://127.0.0.1:8765/callback", "chal", "state", "nonce", "", hint)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatal(err)
		}
		if _, sent := u.Query()["login_hint"]; sent != (hint != "") {
			t.Fatalf("login_hint sent = %v for hint %q", sent, hint)
		}
		if u.Query().Get("login_hint") != hint {
			t.Fatalf("login_hint = %q, want %q", u.Query().Get("login_hint"), hint)
		}
	}
}

// The loopback reply sends the browser to wendy-auth's themed page, built from
// the session's authority — never from the request Host.
func TestOIDCCallbackRedirectsToSignedInPage(t *testing.T) {
	for _, authority := range []string{"https://auth.wendy.dev/realms/acme", "https://auth.wendy.dev"} {
		resultCh := make(chan oidcCallbackResult, 1)
		h := oidcCallbackHandler("st", signedInURL(authority), resultCh)
		req := httptest.NewRequest(http.MethodGet, "http://evil.example/callback?code=c&state=st&iss=x", nil)
		rec := httptest.NewRecorder()
		h(rec, req)

		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: status = %d, want 303", authority, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "https://auth.wendy.dev/signed-in" {
			t.Fatalf("%s: Location = %q, want https://auth.wendy.dev/signed-in", authority, got)
		}
		if res := <-resultCh; res.Code != "c" || res.Err != nil {
			t.Fatalf("%s: result = %+v", authority, res)
		}
	}
}

func TestLoopbackCallbackContract(t *testing.T) {
	results := make(chan oidcCallbackResult, 1)
	server := httptest.NewServer(oidcCallbackHandler("bound-state", signedInURL(DefaultProdAuthBase), results))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Get(server.URL + "/callback?code=fixture-code&state=bound-state&iss=https%3A%2F%2Fauth.wendy.dev%2Frealms%2Facme")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "https://auth.wendy.dev/signed-in" {
		t.Fatalf("callback status=%d redirect=%q", response.StatusCode, response.Header.Get("Location"))
	}
	select {
	case result := <-results:
		if result.Err != nil || result.Code != "fixture-code" {
			t.Fatalf("callback=%+v", result)
		}
	default:
		t.Fatal("callback did not deliver the authorization code")
	}
}
