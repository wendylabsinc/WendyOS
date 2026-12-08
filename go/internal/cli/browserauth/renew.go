package browserauth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// RenewExported rotates an explicitly supplied service login without touching
// the CLI config. Persist each spent refresh handle before further network I/O.
func RenewExported(ctx context.Context, a *config.AuthConfig, leafDue bool, persist func() error) error {
	issuer := strings.TrimSuffix(a.OAuthIssuer, "/")
	u, err := url.Parse(issuer)
	if err != nil {
		return err
	}
	private := a.DPoPPrivateKey
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(private))
	if err != nil {
		return err
	}
	settings := Settings{AuthBase: u.Scheme + "://" + u.Host, ClientID: a.OAuthClientID, IdentityResource: a.PKIResource, IdentityEndpoint: a.PKIEndpoint, CloudResource: a.OAuthResource, CloudGRPC: a.CloudGRPC}
	settings.RelayIssuer = "https://" + strings.TrimSuffix(a.CloudGRPC, ":443")
	if err = settings.Validate(); err != nil {
		return err
	}
	c := a.Certificates[0]
	s := Session{Settings: &settings, key: key, privatePEM: private, Client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	s.meta, err = s.discover(ctx, issuer)
	if err != nil {
		return err
	}
	refresh := func(resource string) (token, map[string]any, error) {
		t, err := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.RefreshToken}, "resource": {resource}})
		if err != nil {
			return t, nil, err
		}
		a.RefreshToken = t.Refresh
		if err = persist(); err != nil {
			return t, nil, err
		}
		claims, err := s.verifyAccess(ctx, t.Access, resource)
		return t, claims, err
	}
	if leafDue {
		t, claims, err := refresh(a.PKIResource)
		if err != nil {
			return err
		}
		subject, _ := claims["sub"].(string)
		if subject == "" {
			return errors.New("PKI token has no subject")
		}
		leaf, err := requestPKIIdentityCertificate(ctx, s.Client, a.PKIEndpoint, private, key, t.Access, c.TenantUUID(), subject)
		if err != nil {
			return err
		}
		if leaf.PrincipalURI != c.PrincipalURI {
			return errors.New("renewal changed operator identity")
		}
		a.Certificates[0] = leaf
		if err = persist(); err != nil {
			return err
		}
	}
	t, _, err := refresh(a.OAuthResource)
	if err != nil {
		return err
	}
	a.APIKey = t.Access
	a.OAuthExpiresAt = time.Now().Add(time.Duration(t.Expires) * time.Second).UTC().Format(time.RFC3339)
	return persist()
}
