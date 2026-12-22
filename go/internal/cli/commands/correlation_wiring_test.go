//go:build darwin || linux || windows

package commands

import (
	"context"
	"crypto/mldsa"
	"net/url"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest/cloudrequesttest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// Every wendy-auth and pki-core call that fails on a service answer reports
// the correlation id the service received.
func TestServiceHTTPFailuresCarryTheReceivedCorrelationID(t *testing.T) {
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		code int
		call func(base string) error
	}{
		{"organization discovery", 500, func(base string) error {
			_, err := discoverOIDCIssuer(ctx, base, "a@example.com")
			return err
		}},
		{"OIDC discovery", 500, func(base string) error {
			_, err := cloudaccess.DiscoverOIDC(ctx, base)
			return err
		}},
		{"token endpoint 400", 400, func(base string) error {
			_, err := cloudaccess.ExchangeDPoPToken(ctx, key, base, base+"/token", url.Values{})
			return err
		}},
		{"token endpoint other status", 401, func(base string) error {
			_, err := cloudaccess.ExchangeDPoPToken(ctx, key, base, base+"/token", url.Values{})
			return err
		}},
		{"service-account token", 500, func(base string) error {
			_, err := cloudaccess.PostForToken(ctx, base, base+"/token", "application/json", nil)
			return err
		}},
		{"issuer JWKS", 500, func(base string) error {
			_, err := cloudaccess.LoadOIDCTokenVerifier(ctx, &cloudaccess.OIDCProviderMetadata{Issuer: base, JWKSURI: base + "/jwks"})
			return err
		}},
		{"pki-core identity", 500, func(base string) error {
			_, err := cloudaccess.RequestPKIIdentityCertificate(ctx, base+"/v1/identity/certificate",
				keyPEM, key, "token", testOperatorTenant, testOperatorSubject)
			return err
		}},
		{"pki-core renew", 500, func(base string) error {
			csrPEM, _ := proofTestCSR(t)
			orig := cloudaccess.RenewCSRForFn
			cloudaccess.RenewCSRForFn = func(config.CertificateInfo) (string, string, error) { return csrPEM, "key-pem", nil }
			defer func() { cloudaccess.RenewCSRForFn = orig }()
			renewKey, _ := mldsa.GenerateKey(mldsa.MLDSA65())
			auth := &config.AuthConfig{Certificates: []config.CertificateInfo{proofTestCert(t, renewKey)}}
			_, _, _, err := cloudaccess.RenewViaPKICoreImpl(ctx, base+"/v1/renew", auth)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := cloudrequesttest.HTTP(t, tc.code)
			srv.Check(t, tc.call(srv.Addr))
		})
	}
}

// An OIDC endpoint that a discovery document puts on another host than the
// issuer's may be a third party, so it gets no correlation id.
func TestOIDCEndpointOffTheIssuerHostGetsNoCorrelationID(t *testing.T) {
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	srv := cloudrequesttest.HTTP(t, 500)
	_, err = cloudaccess.ExchangeDPoPToken(context.Background(), key, "https://auth.example/realms/acme", srv.Addr+"/token", url.Values{})
	if id := cloudrequest.ErrorCorrelationID(err); err == nil || id != "" {
		t.Fatalf("error %v names correlation id %q, want none", err, id)
	}
	_, err = cloudaccess.LoadOIDCTokenVerifier(context.Background(), &cloudaccess.OIDCProviderMetadata{Issuer: "https://auth.example/realms/acme", JWKSURI: srv.Addr + "/jwks"})
	if id := cloudrequest.ErrorCorrelationID(err); err == nil || id != "" {
		t.Fatalf("error %v names correlation id %q, want none", err, id)
	}
	if got := srv.Received(); len(got) != 2 || got[0] != "" || got[1] != "" {
		t.Fatalf("server received correlation ids %q, want two calls without one", got)
	}
}

// Every Cloud gRPC dial path marks a failed call with the id Cloud received,
// and a DPoP failure, which sends nothing, is marked with none: the DPoP
// interceptor runs before the correlation one.
func TestCloudDialsCorrelateCallsAfterDPoP(t *testing.T) {
	brokenKey := dpopBoundSession(t)
	brokenKey.DPoPPrivateKey = "not a key"
	for _, tc := range []struct {
		name string
		dial func(addr string, auth *config.AuthConfig) (*grpc.ClientConn, error)
	}{
		{"shared session dial", func(addr string, auth *config.AuthConfig) (*grpc.ClientConn, error) {
			auth.CloudGRPC = addr
			return dialCloudGRPC(auth)
		}},
		{"commands DPoP dial options", func(addr string, auth *config.AuthConfig) (*grpc.ClientConn, error) {
			return grpc.NewClient(addr, append(dpopDialOptions(auth), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := cloudrequesttest.GRPC(t)
			conn, err := tc.dial(srv.Addr, &config.AuthConfig{APIKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			srv.Check(t, cloudrequesttest.Call(conn))

			bound := *brokenKey
			conn, err = tc.dial(srv.Addr, &bound)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			srv.CheckNoCall(t, cloudrequesttest.Call(conn))
		})
	}
}

// Legacy certificate login's issuance call is marked with the id Cloud received.
func TestLegacyLoginIssuanceCarriesTheReceivedCorrelationID(t *testing.T) {
	srv := cloudrequesttest.GRPC(t)
	_, err := issueLegacyCertificate(context.Background(), srv.Addr, &cloudpb.IssueCertificateRequest{})
	srv.Check(t, err)
}
