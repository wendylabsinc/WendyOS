package browserauth

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
)

// Settings pins the identity, PKI and Cloud services for a deployment. Tool
// arguments and OAuth redirect parameters cannot change these destinations.
type Settings struct {
	AuthBase         string `json:"auth_base"`
	ClientID         string `json:"client_id"`
	IdentityResource string `json:"identity_resource"`
	IdentityEndpoint string `json:"identity_endpoint"`
	CloudResource    string `json:"cloud_resource"`
	CloudGRPC        string `json:"cloud_grpc"`
	RelayIssuer      string `json:"relay_issuer"`
	// BrokerAudience is the audience app secrets are signed for in this
	// deployment; empty means the shared default.
	BrokerAudience string `json:"broker_audience,omitempty"`
}

func (s *Session) settings() Settings {
	if s.Settings != nil {
		return *s.Settings
	}
	return Settings{AuthBase, ClientID, IdentityResource, IdentityEndpoint, CloudResource, "api.dev.wendy.sh:443", "https://api.dev.wendy.sh", ""}
}

func (c Settings) Validate() error {
	if err := explicitHTTPS(c.RelayIssuer); err != nil {
		return err
	}
	if err := c.validateIdentity(); err != nil {
		return err
	}
	relay, _ := url.Parse(c.RelayIssuer)
	host, port, err := net.SplitHostPort(c.CloudGRPC)
	if relay.Path != "" || err != nil || host == "" || port != "443" || strings.ContainsAny(c.CloudGRPC, "/?#@") {
		return fmt.Errorf("invalid Cloud login client or service authority")
	}
	return nil
}

// validateIdentity checks the issuer, PKI and token audience: everything a
// token or certificate renewal contacts. It leaves out the Cloud address.
func (c Settings) validateIdentity() error {
	for _, raw := range []string{c.AuthBase, c.IdentityResource, c.IdentityEndpoint, c.CloudResource} {
		if err := explicitHTTPS(raw); err != nil {
			return err
		}
	}
	auth, _ := url.Parse(c.AuthBase)
	identity, _ := url.Parse(c.IdentityEndpoint)
	if c.ClientID == "" || auth.Path != "" || identity.Path != "/v1/identity/certificate" {
		return fmt.Errorf("invalid Cloud login client or service authority")
	}
	return nil
}

func explicitHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("Cloud login services require explicit HTTPS URLs")
	}
	return nil
}

func (s *Session) validIssuer(raw string) bool {
	u, err := url.Parse(raw)
	base, _ := url.Parse(s.settings().AuthBase)
	if err != nil || base == nil || u.Scheme != "https" || u.Host != base.Host || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return false
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 3 || parts[1] != "realms" || parts[2] == "" {
		return false
	}
	for _, c := range parts[2] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// orgIssuer is a valid issuer other than the system realm, which is never a
// login target. Realm names are compared without case, so /realms/SYSTEM is
// still the system realm.
func (s *Session) orgIssuer(raw string) bool {
	return s.validIssuer(raw) && !strings.EqualFold(raw, s.settings().AuthBase+"/realms/system")
}

// WebSocketURL selects a fixed route at the configured Cloud origin. The
// verified grant still supplies the gRPC authority, never a relay destination.
func (c Settings) WebSocketURL(endpoint string) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	path := "/v2/transport/cloud"
	if endpoint != c.CloudGRPC {
		if _, err := cloudrelay.BrowserBrokerTarget(endpoint); err != nil {
			return "", err
		}
		path = "/v2/transport/broker"
	}
	origin, err := url.Parse(c.RelayIssuer)
	if err != nil {
		return "", err
	}
	origin.Scheme, origin.Path = "wss", path
	return origin.String(), nil
}
