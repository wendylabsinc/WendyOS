package mcp

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// cloudProfile travels with a server and any device connection it hands out.
// Reconnecting must use the same account source, even if another server started
// since the connection was established. The zero value uses in-memory fixtures.
type cloudProfile struct {
	pinned bool
	load   func() (*config.Config, error)
	token  func(*config.AuthConfig) cloudrequest.DPoPTokenProvider
}

var errProfileUnavailable = errors.New("Wendy credentials are unavailable. Check access to the saved profile and retry.")

func (s *mcpServer) currentConfig() (*config.Config, error) {
	if s.profile.load == nil {
		return s.cfg, nil
	}
	cfg, err := s.profile.load()
	if err != nil || cfg == nil {
		// CLI hosts keep the configured startup fallback. Embedded hosts
		// never retain one and must not mistake unreadable storage for logout.
		if s.cfg != nil {
			return s.cfg, nil
		}
		return nil, errProfileUnavailable
	}
	return cfg, nil
}

// SetCloudProfile configures only this server. Call it before starting the host.
func (s *mcpServer) SetCloudProfile(load func() (*config.Config, error), refresh cloudsession.RefreshAccessToken) {
	s.profile.load = load
	s.profile.token = func(a *config.AuthConfig) cloudrequest.DPoPTokenProvider {
		return cloudsession.TokenProvider(a, func(ctx context.Context, current *config.AuthConfig) error {
			if err := refresh(ctx, current); err != nil {
				return err
			}
			// Refresh may reload the session again under the credential lock.
			if s.profile.pinned && profileIdentity(current) != profileIdentity(a) {
				return errProfileUnavailable
			}
			return nil
		})
	}
}

// Credential rotation must preserve the principal. For legacy sessions without
// a principal, require the original credential instead of trusting a reused name.
type loginIdentity struct {
	name, dashboard, endpoint string
	issuer, client, org       string
	service, principal, user  string
	asset                     int
	legacy                    [sha256.Size]byte
}

func profileIdentity(a *config.AuthConfig) loginIdentity {
	id := loginIdentity{
		name: a.Name, dashboard: a.CloudDashboard, endpoint: a.CloudGRPC,
		issuer: a.OAuthIssuer, client: a.OAuthClientID, org: a.OrganizationKey(),
		service: a.ServiceAccount,
	}
	var leaf string
	if len(a.Certificates) > 0 {
		c := a.Certificates[0]
		id.principal, id.user, id.asset = c.PrincipalURI, c.UserID, c.AssetID
		leaf = c.PemCertificate
	}
	if id.principal == "" && id.user == "" && id.service == "" {
		id.legacy = sha256.Sum256([]byte(leaf + "\x00" + a.APIKey))
	}
	return id
}

// pinEmbeddedProfile filters every reload, including explicit endpoint lookups
// and reconnects. A chat opened without a selection cannot inherit a later login.
func (s *mcpServer) pinEmbeddedProfile() {
	load := s.profile.load
	if load == nil {
		return
	}
	// ResolveAuth assigns missing context names. Keep those writes local
	// when a host supplies the same snapshot to multiple conversations.
	var startup config.Config
	if s.cfg != nil {
		startup = *s.cfg
		startup.Auth = append([]config.AuthConfig(nil), s.cfg.Auth...)
	}
	auth, err := config.ResolveAuth(&startup, "", nil)
	s.cfg = nil
	s.profile.pinned = true
	if err != nil {
		s.profile.load = func() (*config.Config, error) { return &config.Config{}, nil }
		return
	}
	want := profileIdentity(auth)
	s.profile.load = func() (*config.Config, error) {
		cfg, err := load()
		if err != nil || cfg == nil {
			return nil, errProfileUnavailable
		}
		for i := range cfg.Auth {
			a := &cfg.Auth[i]
			if profileIdentity(a) == want {
				return &config.Config{Auth: []config.AuthConfig{*a}, CurrentContext: a.Name}, nil
			}
		}
		return nil, errProfileUnavailable
	}
}
