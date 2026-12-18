package browserauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }
func reply(status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}
}

const testIssuer = AuthBase + "/realms/acme"

func setup(t *testing.T, alter func(map[string]any)) (*Session, *int) {
	t.Helper()
	return setupLogin(t, alter, func(s *Session) (string, error) {
		return s.Begin(context.Background(), "", "", "http://localhost:5173/auth/callback")
	})
}

func setupLogin(t *testing.T, alter func(map[string]any), begin func(*Session) (string, error)) (*Session, *int) {
	t.Helper()
	authority, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		t.Fatal(e)
	}
	issuer := testIssuer
	calls := 0
	nonceSent := false
	lastRefresh := ""
	var state, challenge string
	var operatorPublic []byte
	s := &Session{}
	s.Client = doerFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case issuer + "/.well-known/openid-configuration":
			return reply(200, metadata{Issuer: issuer, Authorize: issuer + "/authorize", Token: issuer + "/oauth2/token", JWKS: issuer + "/.well-known/jwks.json"}), nil
		case issuer + "/.well-known/jwks.json":
			return reply(200, map[string]any{"keys": []any{map[string]string{"kid": "test", "alg": "ML-DSA-65", "kty": "AKP", "pub": base64.RawURLEncoding.EncodeToString(authority.Public().(*mldsa.PublicKey).Bytes())}}}), nil
		case issuer + "/userinfo":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "DPoP ") || r.Header.Get("DPoP") == "" {
				t.Fatal("missing UserInfo proof")
			}
			return reply(200, map[string]string{"sub": "operator-test", "email": "operator@example.test"}), nil
		case issuer + "/oauth2/token":
			calls++
			raw, _ := io.ReadAll(r.Body)
			f, _ := url.ParseQuery(string(raw))
			if f.Get("client_id") != ClientID {
				t.Fatal("wrong OAuth client")
			}
			pieces := strings.Split(r.Header.Get("DPoP"), ".")
			if len(pieces) != 3 {
				t.Fatal("missing DPoP proof")
			}
			decode := base64.RawURLEncoding.DecodeString
			hdr, _ := decode(pieces[0])
			payload, _ := decode(pieces[1])
			signature, _ := decode(pieces[2])
			var h struct {
				JWK map[string]string `json:"jwk"`
			}
			_ = json.Unmarshal(hdr, &h)
			pub, _ := decode(h.JWK["pub"])
			if operatorPublic == nil {
				operatorPublic = pub
			}
			if !bytes.Equal(pub, operatorPublic) {
				t.Fatal("operator key changed between token proofs")
			}
			key, e := mldsa.NewPublicKey(mldsa.MLDSA65(), pub)
			if e != nil {
				t.Fatal(e)
			}
			if e = mldsa.Verify(key, []byte(pieces[0]+"."+pieces[1]), signature, nil); e != nil {
				t.Fatal("invalid DPoP signature", e)
			}
			var proof map[string]any
			_ = json.Unmarshal(payload, &proof)
			if proof["htu"] != r.URL.String() || proof["htm"] != "POST" {
				t.Fatal("wrong proof target")
			}
			if !nonceSent {
				nonceSent = true
				response := reply(400, map[string]string{"error": "use_dpop_nonce"})
				response.Header.Set("DPoP-Nonce", "test-nonce")
				return response, nil
			}
			if f.Get("grant_type") == "authorization_code" {
				if proof["nonce"] != "test-nonce" {
					t.Fatal("nonce was not retried")
				}
				hash := sha256.Sum256([]byte(f.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || f.Get("code") != "valid-code" || state == "" {
					t.Fatal("PKCE or code mismatch")
				}
			} else if f.Get("refresh_token") != lastRefresh {
				t.Fatal("wrong refresh token")
			}
			canonical, _ := json.Marshal(h.JWK)
			thumb := sha256.Sum256(canonical)
			claims := map[string]any{"iss": issuer, "aud": f.Get("resource"), "sub": "operator-test", "tenant_uuid": "12345678-1234-1234-1234-123456789abc", "exp": time.Now().Add(time.Hour).Unix(), "cnf": map[string]string{"jkt": base64.RawURLEncoding.EncodeToString(thumb[:])}}
			if alter != nil {
				alter(claims)
			}
			head, _ := json.Marshal(map[string]string{"kid": "test", "alg": "ML-DSA-65"})
			body, _ := json.Marshal(claims)
			input := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
			sig, e := authority.Sign(rand.Reader, []byte(input), crypto.Hash(0))
			if e != nil {
				t.Fatal(e)
			}
			lastRefresh = fmt.Sprintf("refresh-%d", calls)
			// Only the code exchange carries an ID token here: a refresh
			// without one must keep it.
			id := ""
			if f.Get("grant_type") == "authorization_code" {
				id = "id-token-code"
			}
			return reply(200, token{Access: input + "." + base64.RawURLEncoding.EncodeToString(sig), Refresh: lastRefresh, Type: "DPoP", Expires: 3600, ID: id}), nil
		case issuer + "/oauth2/revoke":
			return reply(200, map[string]any{}), nil
		case IdentityEndpoint:
			if !strings.HasPrefix(r.Header.Get("Authorization"), "DPoP ") || r.Header.Get("Content-Type") != "application/pkcs10" {
				t.Fatal("missing PKI binding")
			}
			b, _ := io.ReadAll(r.Body)
			block, _ := pem.Decode(b)
			if block == nil {
				t.Fatal("missing CSR")
			}
			csr, e := x509.ParseCertificateRequest(block.Bytes)
			if e != nil {
				t.Fatal(e)
			}
			if e = csr.CheckSignature(); e != nil {
				t.Fatal(e)
			}
			pub, ok := csr.PublicKey.(*mldsa.PublicKey)
			if !ok || !bytes.Equal(pub.Bytes(), operatorPublic) {
				t.Fatal("CSR key differs from token-bound key")
			}
			pieces := strings.Split(r.Header.Get("DPoP"), ".")
			if len(pieces) != 3 {
				t.Fatal("missing PKI proof")
			}
			payload, _ := base64.RawURLEncoding.DecodeString(pieces[1])
			signature, _ := base64.RawURLEncoding.DecodeString(pieces[2])
			if err := mldsa.Verify(pub, []byte(pieces[0]+"."+pieces[1]), signature, nil); err != nil {
				t.Fatal("PKI proof differs from CSR key", err)
			}
			var proof map[string]any
			_ = json.Unmarshal(payload, &proof)
			hash := sha256.Sum256([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "DPoP ")))
			if proof["htu"] != IdentityEndpoint || proof["htm"] != "POST" || proof["ath"] != base64.RawURLEncoding.EncodeToString(hash[:]) {
				t.Fatal("PKI proof not bound to token and endpoint")
			}
			uri, _ := url.Parse("spiffe://wendy.sh/tenant/12345678-1234-1234-1234-123456789abc/operator/operator-test")
			leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "operator-test"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature}
			der, e := x509.CreateCertificate(rand.Reader, leaf, leaf, csr.PublicKey, authority)
			if e != nil {
				t.Fatal(e)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))}, nil
		}
		t.Fatalf("unexpected outbound endpoint %s", r.URL)
		return nil, nil
	})
	auth, e := begin(s)
	if e != nil {
		t.Fatal(e)
	}
	u, _ := url.Parse(auth)
	state = u.Query().Get("state")
	challenge = u.Query().Get("code_challenge")
	if strings.Contains(auth, "+") || u.Query().Get("resource") != IdentityResource || u.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("invalid authorize request")
	}
	return s, &calls
}
func TestBrowserLoginBoundCertificateAndRefresh(t *testing.T) {
	s, calls := setup(t, nil)
	state := s.state
	profile, e := s.Complete(context.Background(), "valid-code", state, testIssuer)
	if e != nil {
		t.Fatal(e)
	}
	if profile.Tenant != "12345678-1234-1234-1234-123456789abc" || profile.Name != "operator@example.test" || s.certificate.PemPrivateKey == "" || *calls != 3 {
		t.Fatal("incomplete identity or refresh exchange")
	}
	if _, e = s.Complete(context.Background(), "valid-code", state, testIssuer); e == nil {
		t.Fatal("accepted replay")
	}
}
func TestBrowserLoginRejectsCallbackBeforeExchange(t *testing.T) {
	for _, scenario := range []string{"state", "expired", "issuer", "missing-code"} {
		t.Run(scenario, func(t *testing.T) {
			s, calls := setup(t, nil)
			state, issuer, code := s.state, testIssuer, "valid-code"
			switch scenario {
			case "state":
				state = "wrong"
			case "expired":
				s.started = time.Now().Add(-11 * time.Minute)
			case "issuer":
				issuer = "https://attacker.test/realms/system"
			case "missing-code":
				code = ""
			}
			if _, e := s.Complete(context.Background(), code, state, issuer); e == nil {
				t.Fatal("accepted invalid callback")
			}
			if *calls != 0 {
				t.Fatal("sent code before validating callback")
			}
		})
	}
}
func TestBrowserLoginRejectsInvalidClaims(t *testing.T) {
	for _, scenario := range []string{"issuer", "audience", "expiry", "binding", "tenant"} {
		t.Run(scenario, func(t *testing.T) {
			s, _ := setup(t, func(c map[string]any) {
				switch scenario {
				case "issuer":
					c["iss"] = "https://attacker.test"
				case "audience":
					c["aud"] = "wrong"
				case "expiry":
					c["exp"] = 1
				case "binding":
					c["cnf"] = map[string]string{"jkt": "wrong"}
				case "tenant":
					c["tenant_uuid"] = "not-a-uuid"
				}
			})
			if _, e := s.Complete(context.Background(), "valid-code", s.state, testIssuer); e == nil {
				t.Fatal("accepted invalid claims")
			}
		})
	}
}

func TestRealmLoginURL(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{
		{"/realms/acme-123/account/login?email=user%40example.test", true},
		{AuthBase + "/realms/acme-123/account/login?email=user%40example.test", true},
		{"https://attacker.test/realms/acme-123/account/login", false},
		{"//attacker.test/realms/acme-123/account/login", false},
		{"http://auth.dev.wendy.sh/realms/acme-123/account/login", false},
		{"https://user@auth.dev.wendy.sh/realms/acme-123/account/login", false},
		{"realms/acme-123/account/login", false},
		{"/realms//account/login", false},
		{"/realms/%2e%2e/account/login", false},
		{"", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			got, err := issuerFromRealmLoginURL(tc.url)
			if tc.valid {
				if err != nil || got != AuthBase+"/realms/acme-123" {
					t.Fatalf("issuer=%q err=%v", got, err)
				}
			} else if err == nil {
				t.Fatalf("accepted %q", tc.url)
			}
		})
	}
}
func TestBeginRealmDiscovery(t *testing.T) {
	universal := AuthBase + "/authorize?"
	for _, tc := range []struct {
		name, email, issuer string
		lookup              map[string]string
		want, hint          string
	}{
		{name: "no email", want: universal},
		{name: "unknown", email: "user@example.test", lookup: map[string]string{"state": "unknown"}, want: universal, hint: "user@example.test"},
		{name: "system realm", email: "user@example.test", lookup: map[string]string{"loginURL": "/realms/system/account/login"}, want: universal, hint: "user@example.test"},
		{name: "pinned realm", email: "user@example.test", lookup: map[string]string{"realm": "acme", "loginURL": "/realms/acme/account/login"}, want: testIssuer + "/authorize?"},
		{name: "caller realm", issuer: testIssuer, want: testIssuer + "/authorize?"},
		{name: "upper-case system realm", email: "user@example.test", lookup: map[string]string{"realm": "SYSTEM"}, want: universal, hint: "user@example.test"},
		{name: "caller realm skips lookup", email: "user@example.test", issuer: testIssuer, want: testIssuer + "/authorize?", hint: "user@example.test"},
		{name: "caller system realm", issuer: AuthBase + "/realms/system"},
		{name: "caller upper-case system realm", issuer: AuthBase + "/realms/SYSTEM"},
		{name: "caller escaped system realm", issuer: AuthBase + "/realms/%73ystem"},
		{name: "caller foreign issuer", issuer: "https://auth.example.test/realms/acme"},
		{name: "caller issuer path", issuer: testIssuer + "/protocol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := setup(t, nil)
			existing := s.Client
			s.Client = doerFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == AuthBase+"/api/login/realm" {
					if tc.issuer != "" {
						t.Fatal("a pinned realm still looked up the email")
					}
					var body map[string]string
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body["email"] != tc.email {
						t.Fatal("incorrect email lookup")
					}
					return reply(200, tc.lookup), nil
				}
				return existing.Do(r)
			})
			authorize, err := s.Begin(context.Background(), tc.email, tc.issuer, "http://localhost:5173/auth/callback")
			if tc.want == "" {
				if err == nil || authorize != "" {
					t.Fatalf("pinned an invalid realm: %s", authorize)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.issuer != "" {
				if _, err := s.Complete(context.Background(), "valid-code", s.state, AuthBase+"/realms/other"); err == nil || !strings.Contains(err.Error(), "issuer changed") {
					t.Fatalf("pinned realm accepted another realm's callback: %v", err)
				}
			}
			u, _ := url.Parse(authorize)
			if !strings.HasPrefix(authorize, tc.want) || u.Query().Get("login_hint") != tc.hint {
				t.Fatalf("authorize = %s", authorize)
			}
			if tc.want == universal {
				if _, err := s.Complete(context.Background(), "valid-code", s.state, AuthBase+"/realms/system"); err == nil {
					t.Fatal("universal sign-in accepted the system realm")
				}
			}
		})
	}
}

type profileCloudServer struct {
	cloudpbv2.UnimplementedOrganizationServiceServer
	cloudpbv2.UnimplementedAssetServiceServer
	wrongTenant bool
}

func (s profileCloudServer) GetOrganization(_ context.Context, r *cloudpbv2.GetOrganizationRequest) (*cloudpbv2.Organization, error) {
	id := r.Id
	if s.wrongTenant {
		id = "other-tenant"
	}
	return &cloudpbv2.Organization{Id: id, Name: "Research lab"}, nil
}
func (s profileCloudServer) ListAssets(request *cloudpbv2.ListAssetsRequest, _ grpc.ServerStreamingServer[cloudpbv2.ListAssetsResponse]) error {
	if !request.GetOnlineOnly() {
		return fmt.Errorf("expected online-only discovery")
	}
	return nil
}
func TestCloudProfileOrganization(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		t.Run(fmt.Sprint(wrong), func(t *testing.T) {
			s, _ := setup(t, nil)
			p, err := s.Complete(context.Background(), "valid-code", s.state, testIssuer)
			if err != nil {
				t.Fatal(err)
			}
			if p.Email != "operator@example.test" {
				t.Fatal("email must come from UserInfo when absent in token")
			}
			listener := bufconn.Listen(1024 * 1024)
			server := grpc.NewServer()
			defer server.Stop()
			defer listener.Close()
			svc := profileCloudServer{wrongTenant: wrong}
			cloudpbv2.RegisterOrganizationServiceServer(server, svc)
			cloudpbv2.RegisterAssetServiceServer(server, svc)
			go server.Serve(listener)
			_, err = s.Discover(context.Background(), func(ctx context.Context, _ string) (net.Conn, error) {
				conn, err := listener.DialContext(ctx)
				if err == nil {
					context.AfterFunc(ctx, func() { conn.Close() })
				}
				return conn, err
			})
			if err != nil {
				t.Fatal(err)
			}
			p = s.Profile()
			if wrong {
				if p.Organization != "" || p.ProfileWarning == "" {
					t.Fatal("accepted another tenant's name")
				}
			} else if p.Organization != "Research lab" || p.ProfileWarning != "" {
				t.Fatalf("incorrect profile: %+v", p)
			}
		})
	}
}
func TestUserInfoSubjectMismatch(t *testing.T) {
	s, _ := setup(t, nil)
	base := s.Client
	s.Client = doerFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/userinfo") {
			return reply(200, map[string]string{"sub": "other-operator", "email": "wrong@example.test"}), nil
		}
		return base.Do(r)
	})
	p, err := s.Complete(context.Background(), "valid-code", s.state, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	if p.Email != "" || p.ProfileWarning == "" {
		t.Fatal("accepted another operator's profile")
	}
}

func TestBrowserLoginRequestsPerEndpoint(t *testing.T) {
	s, _ := setup(t, nil)
	var mu sync.Mutex
	seen := map[string]int{}
	next := s.Client
	s.Client = doerFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen[r.URL.String()]++
		mu.Unlock()
		return next.Do(r)
	})
	if _, err := s.Complete(context.Background(), "valid-code", s.state, testIssuer); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		testIssuer + "/.well-known/openid-configuration": 1,
		testIssuer + "/.well-known/jwks.json":            1,
		testIssuer + "/oauth2/token":                     3, // code (+ nonce retry) and Cloud refresh
		testIssuer + "/userinfo":                         1,
		IdentityEndpoint:                                 1,
	}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("requests per endpoint = %v, want %v", seen, want)
	}
}

// Certificate and Cloud refresh run together; either failing must leave
// nothing saved and no identity on the Session.
func TestBrowserLoginPartialFailureKeepsNothing(t *testing.T) {
	for failing, want := range map[string]string{"certificate": "pki-core identity endpoint returned 500", "refresh": "invalid_grant"} {
		t.Run(failing, func(t *testing.T) {
			s, _ := setup(t, nil)
			store := &memoryStore{}
			s.Store = store
			next := s.Client
			s.Client = doerFunc(func(r *http.Request) (*http.Response, error) {
				if failing == "certificate" && r.URL.String() == IdentityEndpoint {
					return reply(500, map[string]string{"error": "unavailable"}), nil
				}
				if failing == "refresh" && r.URL.String() == testIssuer+"/oauth2/token" {
					raw, _ := io.ReadAll(r.Body)
					if f, _ := url.ParseQuery(string(raw)); f.Get("grant_type") == "refresh_token" {
						return reply(400, map[string]string{"error": "invalid_grant"}), nil
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
				}
				return next.Do(r)
			})
			if _, err := s.Complete(context.Background(), "valid-code", s.state, testIssuer); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Complete error = %v, want %q", err, want)
			}
			if store.raw != nil || s.certificate != (config.CertificateInfo{}) || s.tokens != (token{}) || s.profile != (Profile{}) {
				t.Fatalf("partial sign-in kept state: saved=%t certificate=%t tokens=%t profile=%+v", store.raw != nil, s.certificate != (config.CertificateInfo{}), s.tokens != (token{}), s.profile)
			}
		})
	}
}
