package commands

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Keeping a refresh successor does not authorize the accompanying access token.
// Exercise the token provider used by Cloud RPCs, not just the JWT verifier.
func TestOAuthRefreshCheckpointRejectsInvalidAccessTokens(t *testing.T) {
	wrongSigner, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		signer *ecdsa.PrivateKey
		want   string
	}{
		{name: "signature", signer: wrongSigner, want: "signature verification failed"},
		{name: "audience", mutate: func(c map[string]any) { c["aud"] = "https://another.example/api" }, want: "token audience"},
		{name: "DPoP binding", mutate: func(c map[string]any) { c["cnf"] = map[string]string{"jkt": "another-key"} }, want: "expected DPoP key"},
		{name: "issuer", mutate: func(c map[string]any) { c["iss"] = "https://another.example/realm" }, want: "token issuer"},
		{name: "missing subject", mutate: func(c map[string]any) { delete(c, "sub") }, want: "no sub claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := reissueTestOptions{cloudAccessToken: func(authority *ecdsa.PrivateKey, claims map[string]any) string {
				if tc.mutate != nil {
					tc.mutate(claims)
				}
				if tc.signer != nil {
					authority = tc.signer
				}
				return testES256Token(t, authority, "authority", claims)
			}}
			auth, tokens, issues := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour), opts)
			originalAPIKey := auth.APIKey
			auth.OAuthExpiresAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			originalExpiry := auth.OAuthExpiresAt
			if err := persistOAuthSession(auth); err != nil {
				t.Fatal(err)
			}
			provider := cloudsession.TokenProvider(auth, ensureOAuthAccessToken)
			access, key, err := provider(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s rejection, got %v", tc.name, err)
			}
			if access != "" || key != nil {
				t.Fatal("Cloud RPC provider returned credentials after token validation failed")
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			saved := cfg.Auth[0]
			if saved.RefreshToken != "refresh-2" || tokens.Load() != 1 || issues.Load() != 0 {
				t.Fatal("invalid access token did not retain exactly the rotated successor")
			}
			if saved.APIKey != originalAPIKey || saved.OAuthExpiresAt != originalExpiry {
				t.Fatal("invalid access token or expiry replaced the previously saved credentials")
			}
			if auth.APIKey != originalAPIKey || auth.OAuthExpiresAt != originalExpiry {
				t.Fatal("invalid access token mutated the caller's credentials")
			}
		})
	}
}

func TestCertificateRefreshPreservesIndependentCloudToken(t *testing.T) {
	auth, tokens, issues := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	originalAPIKey, originalExpiry := auth.APIKey, auth.OAuthExpiresAt
	keyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := operatorJWKThumbprint(key)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := discoverOIDC(context.Background(), auth.OAuthIssuer)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := loadOIDCTokenVerifier(context.Background(), meta)
	if err != nil {
		t.Fatal(err)
	}
	beforeClaims, err := verifyAccessToken(verifier, originalAPIKey, auth.OAuthResource, thumbprint)
	if err != nil || beforeClaims["sub"] != testOperatorSubject {
		t.Fatalf("fixture Cloud token must be verified for the held operator: %v", err)
	}
	if err := prepareDefaultCloudCertificate(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	saved := cfg.Auth[0]
	savedKeyPEM, err := saved.OAuthDPoPKey()
	if err != nil || savedKeyPEM != keyPEM {
		t.Fatal("renewal changed the saved Cloud token's DPoP key")
	}
	if saved.APIKey != originalAPIKey || saved.OAuthExpiresAt != originalExpiry {
		t.Fatal("certificate renewal replaced independent Cloud access token")
	}
	// Verify the actual saved JWT against the issuer and the actual renewed
	// certificate's identity/key; a literal placeholder token cannot prove this.
	principal, err := certs.ParsePrincipal(saved.Certificates[0].CertificatePrincipal())
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := certs.ParseStoredLeaf(saved.Certificates[0].PemCertificate)
	if err != nil {
		t.Fatal(err)
	}
	expectedPublicKey, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	renewedPublicKey, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(expectedPublicKey, renewedPublicKey) {
		t.Fatal("renewed certificate changed the Cloud token's DPoP-bound key")
	}
	claims, err := verifyAccessToken(verifier, saved.APIKey, saved.OAuthResource, thumbprint)
	if err != nil || claims["sub"] != principal.EntityID || claims["sub"] != beforeClaims["sub"] {
		t.Fatalf("preserved Cloud token does not match renewed operator identity: %v", err)
	}
	if saved.RefreshToken != "refresh-2" || tokens.Load() != 1 || issues.Load() != 1 {
		t.Fatal("renewal did not preserve the one-exchange independent-token flow")
	}
}
