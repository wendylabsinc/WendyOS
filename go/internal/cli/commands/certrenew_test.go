package commands

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestCertNeedsRenewal(t *testing.T) {
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		notAfter time.Time
		want     bool
	}{
		{"fresh, hours left", now.Add(4 * time.Hour), false},
		{"just outside the lead time", now.Add(cloudaccess.RenewLeadTime + time.Minute), false},
		{"inside the lead time", now.Add(cloudaccess.RenewLeadTime - time.Minute), true},
		{"already expired", now.Add(-time.Minute), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cloudaccess.CertNeedsRenewal(tc.notAfter, now, cloudaccess.RenewLeadTime); got != tc.want {
				t.Errorf("cloudaccess.CertNeedsRenewal() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSplitLeafAndChain(t *testing.T) {
	const leaf = "-----BEGIN CERTIFICATE-----\nQUFB\n-----END CERTIFICATE-----\n"
	const inter = "-----BEGIN CERTIFICATE-----\nQkJC\n-----END CERTIFICATE-----\n"

	t.Run("leaf and chain are split", func(t *testing.T) {
		gotLeaf, gotChain, err := cloudaccess.SplitLeafAndChain(leaf + inter)
		if err != nil {
			t.Fatalf("cloudaccess.SplitLeafAndChain: %v", err)
		}
		if gotLeaf != leaf {
			t.Errorf("leaf = %q, want %q", gotLeaf, leaf)
		}
		if gotChain != inter {
			t.Errorf("chain = %q, want %q", gotChain, inter)
		}
	})

	t.Run("leaf only yields an empty chain", func(t *testing.T) {
		gotLeaf, gotChain, err := cloudaccess.SplitLeafAndChain(leaf)
		if err != nil {
			t.Fatalf("cloudaccess.SplitLeafAndChain: %v", err)
		}
		if gotLeaf != leaf || gotChain != "" {
			t.Errorf("got (%q, %q), want (leaf, empty)", gotLeaf, gotChain)
		}
	})

	t.Run("no certificate is an error", func(t *testing.T) {
		if _, _, err := cloudaccess.SplitLeafAndChain("not pem at all"); err == nil {
			t.Fatal("expected an error for a response carrying no certificate")
		}
	})
}

// stubPreflight pins the clock and the renew endpoint, and captures whatever
// the pre-flight persists.
func stubPreflight(t *testing.T, now time.Time, endpoint string) *config.CertificateInfo {
	t.Helper()
	origNow := cloudaccess.TimeNowFn
	cloudaccess.TimeNowFn = func() time.Time { return now }
	t.Cleanup(func() { cloudaccess.TimeNowFn = origNow })

	t.Setenv(cloudaccess.RenewEndpointEnv, endpoint)

	saved := new(config.CertificateInfo)
	origPersist := cloudaccess.PersistRenewedCertificate
	cloudaccess.PersistRenewedCertificate = func(_ *config.AuthConfig, updated config.CertificateInfo) error {
		*saved = updated
		return nil
	}
	t.Cleanup(func() { cloudaccess.PersistRenewedCertificate = origPersist })
	return saved
}

func stubRenewCall(t *testing.T, certPEM, chainPEM, keyPEM string, err error) *int {
	t.Helper()
	calls := new(int)
	orig := cloudaccess.RenewViaPKICore
	cloudaccess.RenewViaPKICore = func(context.Context, string, *config.AuthConfig) (string, string, string, error) {
		*calls++
		return certPEM, chainPEM, keyPEM, err
	}
	t.Cleanup(func() { cloudaccess.RenewViaPKICore = orig })
	return calls
}

func authWithLeaf() *config.AuthConfig {
	return &config.AuthConfig{
		CloudGRPC:    "api.wendy.sh:443",
		Certificates: []config.CertificateInfo{{PemCertificate: "stored-leaf", OrganizationID: 7}},
	}
}

func TestEnsureFreshCertificate(t *testing.T) {
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

	stubLeafExpiry := func(t *testing.T, notAfter time.Time, err error) {
		t.Helper()
		orig := cloudaccess.LeafNotAfterFn
		cloudaccess.LeafNotAfterFn = func(string) (time.Time, error) { return notAfter, err }
		t.Cleanup(func() { cloudaccess.LeafNotAfterFn = orig })
	}

	t.Run("fresh certificate is left alone", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		calls := stubRenewCall(t, "", "", "", nil)
		stubLeafExpiry(t, now.Add(4*time.Hour), nil)

		if err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf()); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil", err)
		}
		if *calls != 0 {
			t.Errorf("renew calls = %d, want 0 for a fresh certificate", *calls)
		}
	})

	t.Run("near expiry renews and persists", func(t *testing.T) {
		saved := stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		calls := stubRenewCall(t, "new-leaf", "new-chain", "new-key", nil)
		stubLeafExpiry(t, now.Add(time.Minute), nil)

		auth := authWithLeaf()
		if err := cloudaccess.EnsureFreshCertificate(context.Background(), auth); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil", err)
		}
		if *calls != 1 {
			t.Fatalf("renew calls = %d, want 1", *calls)
		}
		if saved.PemCertificate != "new-leaf" || saved.PemPrivateKey != "new-key" {
			t.Errorf("persisted %+v, want the renewed material", *saved)
		}
		if auth.Certificates[0].PemCertificate != "new-leaf" {
			t.Error("in-memory auth entry was not updated with the renewed leaf")
		}
		if saved.OrganizationID != 7 {
			t.Errorf("OrganizationID = %d, want 7 carried forward", saved.OrganizationID)
		}
	})

	t.Run("already expired skips the round trip and reports", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		calls := stubRenewCall(t, "", "", "", nil)
		stubLeafExpiry(t, now.Add(-time.Minute), nil)

		err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf())
		if !errors.Is(err, cloudaccess.ErrCertExpired) {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want cloudaccess.ErrCertExpired", err)
		}
		if *calls != 0 {
			t.Errorf("renew calls = %d, want 0: past expiry the renew frontend needs a grant", *calls)
		}
	})

	t.Run("no endpoint configured stays silent while still valid", func(t *testing.T) {
		stubPreflight(t, now, "")
		calls := stubRenewCall(t, "", "", "", nil)
		stubLeafExpiry(t, now.Add(time.Minute), nil)

		if err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf()); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil when nothing is configured to renew against", err)
		}
		if *calls != 0 {
			t.Errorf("renew calls = %d, want 0", *calls)
		}
	})

	t.Run("denial is surfaced, not swallowed", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		denial := cloudaccess.RenewUnavailableError{Reason: "this certificate is not renewable, or its renewal budget is used up", Detail: "renewal budget exhausted"}
		stubRenewCall(t, "", "", "", denial)
		stubLeafExpiry(t, now.Add(time.Minute), nil)

		err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf())
		var got cloudaccess.RenewUnavailableError
		if !errors.As(err, &got) {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want a cloudaccess.RenewUnavailableError", err)
		}
		if got.Detail != "renewal budget exhausted" {
			t.Errorf("detail = %q, want the frontend's own detail carried through", got.Detail)
		}
	})

	t.Run("transport failure while still valid does not block the command", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		stubRenewCall(t, "", "", "", errors.New("dial tcp: connection refused"))
		stubLeafExpiry(t, now.Add(time.Minute), nil)

		if err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf()); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil: the stored cert still has life left", err)
		}
	})

	t.Run("unparseable stored certificate is not diagnosed here", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		calls := stubRenewCall(t, "", "", "", nil)
		stubLeafExpiry(t, time.Time{}, errors.New("bad pem"))

		if err := cloudaccess.EnsureFreshCertificate(context.Background(), authWithLeaf()); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil", err)
		}
		if *calls != 0 {
			t.Errorf("renew calls = %d, want 0", *calls)
		}
	})

	t.Run("no certificates is a no-op", func(t *testing.T) {
		stubPreflight(t, now, "https://renew.example:8451/v1/renew")
		if err := cloudaccess.EnsureFreshCertificate(context.Background(), &config.AuthConfig{}); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate() = %v, want nil", err)
		}
		if err := cloudaccess.EnsureFreshCertificate(context.Background(), nil); err != nil {
			t.Fatalf("cloudaccess.EnsureFreshCertificate(nil) = %v, want nil", err)
		}
	})
}

// TestRenewStatusMapping pins the HTTP contract of pki-core's renew frontend:
// each status has a different remedy, and collapsing them is what made the old
// behaviour misleading.
func TestRenewStatusMapping(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       any
		wantErr    bool
		wantDetail string
	}{
		{name: "200 returns the renewed chain", status: http.StatusOK,
			body: cloudaccess.RenewSuccessBody{Certificate: "-----BEGIN CERTIFICATE-----\nQUFB\n-----END CERTIFICATE-----\n"}},
		{name: "202 needs a grant", status: http.StatusAccepted,
			body: map[string]string{"detail": "grant required"}, wantErr: true, wantDetail: "grant required"},
		{name: "403 not renewable or budget used", status: http.StatusForbidden,
			body: map[string]string{"detail": "renewal budget exhausted"}, wantErr: true, wantDetail: "renewal budget exhausted"},
		{name: "401 possession not proven", status: http.StatusUnauthorized,
			body: map[string]string{}, wantErr: true},
		{name: "500 is reported as itself", status: http.StatusInternalServerError,
			body: map[string]string{}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/renew" {
					t.Errorf("path = %q, want /v1/renew", r.URL.Path)
				}
				if r.Method != http.MethodPost {
					t.Errorf("method = %q, want POST", r.Method)
				}
				var got cloudaccess.RenewRequestBody
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("request body did not decode: %v", err)
				} else if got.CSR == "" {
					t.Error("request carried no csr")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			// Exercise the status mapping without real mTLS: the handshake is
			// pki-core's possession proof and is covered there, not here.
			origClient := cloudaccess.RenewHTTPClientForFn
			cloudaccess.RenewHTTPClientForFn = func(config.CertificateInfo) (*http.Client, error) {
				return srv.Client(), nil
			}
			t.Cleanup(func() { cloudaccess.RenewHTTPClientForFn = origClient })

			csrPEM, _ := proofTestCSR(t)
			origCSR := cloudaccess.RenewCSRForFn
			cloudaccess.RenewCSRForFn = func(config.CertificateInfo) (string, string, error) {
				return csrPEM, "key-pem", nil
			}
			t.Cleanup(func() { cloudaccess.RenewCSRForFn = origCSR })

			key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
			auth := &config.AuthConfig{Certificates: []config.CertificateInfo{proofTestCert(t, key)}}
			certPEM, _, keyPEM, err := cloudaccess.RenewViaPKICoreImpl(context.Background(), srv.URL+"/v1/renew", auth)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for status %d", tc.status)
				}
				var ru cloudaccess.RenewUnavailableError
				if !errors.As(err, &ru) {
					t.Fatalf("err = %v, want a cloudaccess.RenewUnavailableError", err)
				}
				if tc.wantDetail != "" && ru.Detail != tc.wantDetail {
					t.Errorf("detail = %q, want %q", ru.Detail, tc.wantDetail)
				}
				return
			}
			if err != nil {
				t.Fatalf("cloudaccess.RenewViaPKICore: %v", err)
			}
			if certPEM == "" || keyPEM != "key-pem" {
				t.Errorf("got cert %q key %q, want the renewed leaf and the new key", certPEM, keyPEM)
			}
		})
	}
}

func TestRenewEndpointDerivesTheSessionsOwnPKI(t *testing.T) {
	for _, tc := range []struct {
		name           string
		auth           *config.AuthConfig
		override, want string
	}{
		{name: "cloud host alone derives nothing", auth: &config.AuthConfig{CloudGRPC: "api.dev.wendy.sh:443"}},
		{name: "any deployment derives its own sibling", auth: &config.AuthConfig{PKIEndpoint: "https://identity.pki.example.com/v1/identity/certificate"}, want: "https://renew.pki.example.com/v1/renew"},
		{name: "port is carried across", auth: &config.AuthConfig{PKIEndpoint: "https://identity.pki.example:8451/v1/identity/certificate"}, want: "https://renew.pki.example:8451/v1/renew"},
		{name: "identity must be its own label", auth: &config.AuthConfig{PKIEndpoint: "https://identityx.pki.example/v1/identity/certificate"}},
		{name: "no host beyond the label", auth: &config.AuthConfig{PKIEndpoint: "https://identity./v1/identity/certificate"}},
		{name: "plaintext derives nothing", auth: &config.AuthConfig{PKIEndpoint: "http://identity.pki.example/v1/identity/certificate"}},
		{name: "userinfo derives nothing", auth: &config.AuthConfig{PKIEndpoint: "https://user@identity.pki.example/v1/identity/certificate"}},
		{name: "identity deployment", auth: &config.AuthConfig{PKIEndpoint: "https://identity.dev.pki.wendy.sh/v1/identity/certificate"}, want: "https://renew.dev.pki.wendy.sh/v1/renew"},
		{name: "explicit override", auth: &config.AuthConfig{CloudGRPC: "api.dev.wendy.sh:443"}, override: " https://renew.example/v1/renew ", want: "https://renew.example/v1/renew"},
		{name: "cloud host never overrides the session's own PKI", auth: &config.AuthConfig{CloudGRPC: "api.dev.wendy.sh:443", PKIEndpoint: "https://identity.example/v1/identity/certificate"}, want: "https://renew.example/v1/renew"},
		{name: "a PKI host with no identity label derives nothing", auth: &config.AuthConfig{CloudGRPC: "api.dev.wendy.sh:443", PKIEndpoint: "https://pki.example/v1/identity/certificate"}},
		{name: "unknown deployment", auth: &config.AuthConfig{CloudGRPC: "api.example:443"}},
		{name: "a lookalike suffix is simply another deployment", auth: &config.AuthConfig{PKIEndpoint: "https://identity.dev.pki.wendy.sh.example/v1/identity/certificate"}, want: "https://renew.dev.pki.wendy.sh.example/v1/renew"},
		{name: "no session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cloudaccess.RenewEndpointEnv, tc.override)
			if got := cloudaccess.RenewEndpoint(tc.auth); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnsureFreshCertificateDerivesTheRenewEndpoint(t *testing.T) {
	now := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	stubPreflight(t, now, "")
	origLeaf := cloudaccess.LeafNotAfterFn
	cloudaccess.LeafNotAfterFn = func(string) (time.Time, error) { return now.Add(time.Minute), nil }
	t.Cleanup(func() { cloudaccess.LeafNotAfterFn = origLeaf })
	origRenew := cloudaccess.RenewViaPKICore
	var endpoint string
	cloudaccess.RenewViaPKICore = func(_ context.Context, e string, _ *config.AuthConfig) (string, string, string, error) {
		endpoint = e
		return "leaf", "chain", "key", nil
	}
	t.Cleanup(func() { cloudaccess.RenewViaPKICore = origRenew })
	auth := authWithLeaf()
	auth.PKIEndpoint = "https://identity.dev.pki.wendy.sh/v1/identity/certificate"
	if err := cloudaccess.EnsureFreshCertificate(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	if endpoint != "https://renew.dev.pki.wendy.sh/v1/renew" {
		t.Fatalf("unexpected renewal endpoint %q", endpoint)
	}
}

func TestPersistRenewedCertificateSelectsExactSession(t *testing.T) {
	const tenantA = "11111111-1111-4111-8111-111111111111"
	const tenantB = "22222222-2222-4222-8222-222222222222"
	session := func(issuer, tenant string, org int) config.AuthConfig {
		principal := ""
		if tenant != "" {
			principal = "spiffe://wendy.sh/tenant/" + tenant + "/operator/alice"
		}
		return config.AuthConfig{CloudGRPC: "api.example:443", CloudDashboard: "https://cloud.example", OAuthIssuer: issuer,
			Certificates: []config.CertificateInfo{{PrincipalURI: principal, OrganizationID: org, PemCertificate: "original"}}}
	}
	for _, entries := range [][]config.AuthConfig{
		{session("issuer-a", tenantA, 0), session("issuer-b", tenantA, 0), session("issuer-b", tenantB, 0)},
		{session("", "", 7), session("", "", 8)},
	} {
		load := seedConfig(t, &config.Config{Auth: entries})
		selected := entries[len(entries)-1]
		updated := selected.Certificates[0]
		updated.PemCertificate = "renewed"
		if err := cloudaccess.PersistRenewedCertificate(&selected, updated); err != nil {
			t.Fatal(err)
		}
		got := load()
		for i, auth := range got.Auth {
			want := "original"
			if i == len(entries)-1 {
				want = "renewed"
			}
			if auth.Certificates[0].PemCertificate != want {
				t.Fatalf("session %d: got %q, want %q", i, auth.Certificates[0].PemCertificate, want)
			}
		}
	}
}

func TestCertificateRenewalMarginScalesWithLifetime(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct{ lifetime, margin time.Duration }{
		{time.Second, time.Second / 3}, {10 * time.Minute, 200 * time.Second},
		{15 * time.Minute, 5 * time.Minute}, {45 * time.Minute, 15 * time.Minute}, {24 * time.Hour, 15 * time.Minute},
	} {
		t.Run(tc.lifetime.String(), func(t *testing.T) {
			keyPEM, key := newP256KeyPEM(t)
			_ = keyPEM
			leaf := reissueTestLeaf(t, key, testOperatorTenant, testOperatorSubject, now, now.Add(tc.lifetime))
			margin := cloudaccess.CertificateRenewalMargin(leaf)
			if margin != tc.margin {
				t.Fatalf("margin=%s want %s", margin, tc.margin)
			}
			expiry := now.Add(tc.lifetime)
			if cloudaccess.CertNeedsRenewal(expiry, expiry.Add(-margin), margin) {
				t.Fatal("renewed at the margin boundary")
			}
			if !cloudaccess.CertNeedsRenewal(expiry, expiry.Add(-margin).Add(time.Nanosecond), margin) {
				t.Fatal("did not renew inside margin")
			}
			if cloudaccess.CertNeedsRenewal(expiry, now, margin) {
				t.Fatal("fresh short-lived certificate needs renewal")
			}
		})
	}
}

func TestCertificateRenewalMarginClampsInvalidLifetime(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, lifetime := range []time.Duration{0, -time.Second, -time.Hour} {
		t.Run(lifetime.String(), func(t *testing.T) {
			_, key := newP256KeyPEM(t)
			leaf := reissueTestLeaf(t, key, testOperatorTenant, testOperatorSubject, now, now.Add(lifetime))
			if margin := cloudaccess.CertificateRenewalMargin(leaf); margin != 0 {
				t.Fatalf("invalid signed lifetime produced margin %s, want zero", margin)
			}
		})
	}
}
