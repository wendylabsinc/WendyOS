package cloudconnect

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestDefaultRenewsEachSelectedAccountIndependently(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	tokens := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"issuer":"http://%[1]s","authorization_endpoint":"http://%[1]s/auth","token_endpoint":"http://%[1]s/token"}`, r.Host)
		case "/token":
			tokens <- r.FormValue("refresh_token")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	const tenant = "11111111-1111-4111-8111-111111111111"
	cfg := &config.Config{}
	for _, name := range []string{"first", "second"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		uri, err := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/operator/" + name)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(1), URIs: []*url.URL{uri}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		dpop, err := certs.GenerateMLDSAKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Auth = append(cfg.Auth, config.AuthConfig{
			Name: name, CloudGRPC: name + ".example:443",
			OAuthIssuer: server.URL, OAuthClientID: "test", DPoPPrivateKey: dpop, RefreshToken: name,
			Certificates: []config.CertificateInfo{{
				PemCertificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
			}},
		})
	}
	for _, auth := range cfg.Auth {
		cfg.CurrentContext = auth.Name
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		_, err := Connect(t.Context(), cloudsession.Selector{Endpoint: auth.CloudGRPC, TenantUUID: tenant, AssetUUID: "22222222-2222-4222-8222-222222222222"})
		if !cloudaccess.IsOIDCSignInRefused(err) || strings.Contains(err.Error(), "wendy auth") {
			t.Fatalf("%s: %v", auth.Name, err)
		}
		select {
		case got := <-tokens:
			if got != auth.Name {
				t.Fatalf("renewed %q for %q", got, auth.Name)
			}
		default:
			t.Fatalf("no refresh attempt for %q", auth.Name)
		}
	}
}
