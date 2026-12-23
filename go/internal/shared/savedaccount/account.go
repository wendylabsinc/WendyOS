// Package savedaccount reads display metadata and selects existing app contexts.
package savedaccount

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

// Info exposes display metadata only, never credentials.
type Info struct {
	State                 uint32 // 0 signed out, 1 signed in, 2 sign-in required
	Context, Cloud, Email string
	Active                bool
}

func Current() (Info, error) {
	cfg, err := config.Load()
	if err != nil {
		return Info{}, err
	}
	if len(cfg.Auth) == 0 {
		return Info{}, nil
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return Info{}, err
	}
	info := Describe(*auth)
	info.Active = true
	return info, nil
}

func Describe(auth config.AuthConfig) Info {
	state := uint32(1)
	if auth.APIKey == "" && auth.RefreshToken == "" && auth.ServiceAccount == "" && len(auth.Certificates) == 0 {
		state = 0
	}
	if expiry, err := time.Parse(time.RFC3339, auth.OAuthExpiresAt); err == nil && time.Now().After(expiry) && auth.RefreshToken == "" && auth.ServiceAccount == "" {
		state = 2
	}
	email := ""
	// Display metadata only. This decoding never establishes identity or authorizes a connection.
	if token, err := auth.BearerToken(); err == nil {
		if claims, err := UnverifiedClaims(token); err == nil {
			email, _ = claims["email"].(string)
		}
	}
	return Info{State: state, Context: auth.Name, Cloud: Endpoint(auth), Email: email}
}

// SelectMobile selects an exact saved context in the app's own sandbox.
// Call only after joining the previous embedded broker and device connections.
func SelectMobile(name, organization string) error {
	return config.Update(func(cfg *config.Config) (bool, error) {
		selected, ok := cfg.ContextByName(name)
		if !ok {
			return false, fmt.Errorf("this saved account is no longer available; sign in again")
		}
		if organization != "" && (len(selected.Certificates) == 0 || selected.Certificates[0].TenantUUID() != organization) {
			return false, fmt.Errorf("sign in to this organization before joining its Wendy Net")
		}
		changed := cfg.CurrentContext != name
		cfg.CurrentContext = name
		return changed, nil
	})
}

type Choice struct {
	Info
	OrganizationID, OrganizationName string
}

// Choices includes legacy organization IDs for the desktop picker.
func Choices() ([]Choice, error) { return choices(false) }

// TenantChoices uses tenant UUIDs and gRPC endpoints for mobile mesh selection.
func TenantChoices() ([]Choice, error) { return choices(true) }

func choices(tenantOnly bool) ([]Choice, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	current, _ := config.ResolveAuth(cfg, "", nil)
	result := make([]Choice, 0, len(cfg.Auth))
	for _, auth := range cfg.Auth {
		info := Describe(auth)
		info.Active = current != nil && current.Name == auth.Name
		item := Choice{Info: info}
		if len(auth.Certificates) > 0 {
			endpoint := info.Cloud
			item.OrganizationID = auth.OrganizationKey()
			if tenantOnly {
				endpoint = auth.CloudGRPC
				item.OrganizationID = auth.Certificates[0].TenantUUID()
			}
			item.OrganizationName = config.OrganizationName(endpoint, item.OrganizationID)
		} else if !tenantOnly {
			item.OrganizationName = config.OrganizationName(info.Cloud, "")
		}
		result = append(result, item)
	}
	return result, nil
}

// Select an exact saved context, with the same certificate requirement as auth
// use. Updating under the configuration lock preserves concurrent token refreshes.
func SelectCertified(name string) error {
	_, err := selectCertified(name, nil)
	return err
}

// SelectPicked checks that a name still identifies the account shown in the
// picker and returns the record selected under the configuration lock.
func SelectPicked(chosen config.AuthConfig) (*config.AuthConfig, error) {
	return selectCertified(chosen.Name, &chosen)
}

func sameIdentity(a, b config.AuthConfig) bool {
	if len(a.Certificates) == 0 || len(b.Certificates) == 0 ||
		a.CloudGRPC != b.CloudGRPC || a.CloudDashboard != b.CloudDashboard ||
		a.OAuthIssuer != b.OAuthIssuer || a.OrganizationKey() != b.OrganizationKey() ||
		a.ServiceAccount != b.ServiceAccount {
		return false
	}
	x, y := a.Certificates[0], b.Certificates[0]
	if x.PrincipalURI != y.PrincipalURI || x.UserID != y.UserID {
		return false
	}
	// For legacy accounts without a stable principal, fail closed if the
	// certificate changed while the picker was open.
	return x.PrincipalURI != "" || x.UserID != "" || a.ServiceAccount != "" || x.PemCertificate == y.PemCertificate
}

func selectCertified(name string, chosen *config.AuthConfig) (*config.AuthConfig, error) {
	var committed *config.AuthConfig
	err := config.Update(func(cfg *config.Config) (bool, error) {
		selected, ok := cfg.ContextByName(name)
		if !ok {
			return false, failure.Wrap(fmt.Errorf("this saved account is no longer available; sign in again"), failure.AuthenticationRequired, failure.SignIn)
		}
		if len(selected.Certificates) == 0 {
			return false, failure.Wrap(fmt.Errorf("this account needs to sign in again before it can be selected"), failure.AuthenticationRequired, failure.SignIn)
		}
		if chosen != nil && !sameIdentity(*chosen, *selected) {
			return false, fmt.Errorf("auth context %q changed; select the account again", name)
		}
		committed = selected
		changed := cfg.CurrentContext != selected.Name
		cfg.CurrentContext = selected.Name
		return changed, nil
	})
	if err != nil {
		return nil, err
	}
	return committed, nil
}

// UnverifiedClaims is for display only and must never authorize access.
func UnverifiedClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("not a compact JWS (%d segments)", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decoding token payload: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("parsing token claims: %w", err)
	}
	return claims, nil
}

// Endpoint is for display only and must never authorize access.
func Endpoint(auth config.AuthConfig) string {
	if auth.CloudDashboard != "" {
		return auth.CloudDashboard
	}
	return auth.CloudGRPC
}
