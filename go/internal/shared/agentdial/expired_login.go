package agentdial

import (
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// ExpiredLogin is the stored login whose operator certificate a device needs,
// found expired by this computer's clock when that device refused the
// handshake.
//
// A device enrolled in a pki-core tenant only accepts that tenant's operator
// certificates. Its certificate names the tenant, so the CLI can tell which
// stored login it needed even when the dial ladder presented another one: the
// ladder skips expired logins whenever some other login is still valid, and on
// 2026-10-28 mesh-1 was offered a valid certificate for a different tenant
// while its own tenant's login had expired. The rejection was then reported as
// a possible device clock error and answered with time proofs.
type ExpiredLogin struct {
	Identity config.LoginIdentity
	Tenant   string
	Context  string // auth context holding the login; "" when it is not stored
	Label    string // organization name, or the tenant when no name is cached
	NotAfter time.Time
	// renewable is an OAuth session: its refresh token mints a new certificate
	// without a browser, as 'wendy auth refresh-certs' does.
	Renewable bool
	// loginStep is the one next step when renewal is impossible or fails.
	LoginStep string
}

func (l *ExpiredLogin) Message() string {
	who := l.Label
	if l.Context != "" {
		who = fmt.Sprintf("%s (auth context %q)", l.Label, l.Context)
	}
	return fmt.Sprintf("Your Wendy login for %s expired at %s.", who, l.NotAfter.UTC().Format("2006-01-02 15:04 UTC"))
}

// ExpiredLoginFrom returns the expired login a handshake rejection carries.
func ExpiredLoginFrom(err error) *ExpiredLogin {
	var rejection TLSHandshakeRejectedError
	if errors.As(err, &rejection) {
		return rejection.ExpiredLogin
	}
	return nil
}

// PinnedRefusalError returns failure, or the missing or expired login that
// explains it.
//
// With no stored certificate at all the ladder had nothing to dial with, so
// the refusal is the missing login and not a statement about the device.
//
// A pinned device that rejected our certificate at some candidate address
// ends in the pinned refusal, which says nothing about why. If every stored
// login for the pinned tenant has expired, that is why: recovery must renew it
// rather than treat the rejection as a clock error. The refusal stays in the
// chain, so the Bluetooth fallback it blocks stays blocked.
func PinnedRefusalError(failure *NoAuthenticatedEndpointError, tenant string, credentials []config.CertificateInfo, now time.Time) error {
	if len(credentials) == 0 {
		return MissingLoginError{Refusal: failure}
	}
	if failure.CertSeen && tenant != "" {
		if login := ExpiredLoginForTenant(tenant, credentials, now); login != nil {
			return TLSHandshakeRejectedError{Cause: failure, ExpiredLogin: login}
		}
	}
	return failure
}

// ExpiredLoginForTenant reports the stored login for tenant when every
// certificate it holds for that tenant has expired. Credentials is the
// snapshot the dial used, expired ones included. It returns nil when there is
// no login for the tenant, when one of them is still valid (expiry is then not
// why the device refused), or when a certificate cannot be read.
func ExpiredLoginForTenant(tenant string, credentials []config.CertificateInfo, now time.Time) *ExpiredLogin {
	var latest *config.CertificateInfo
	var latestNotAfter time.Time
	for i := range credentials {
		credential := &credentials[i]
		if credential.TenantUUID() != tenant {
			continue
		}
		notAfter, ok := cloudaccess.CertificateNotAfter(*credential)
		if !ok || !now.After(notAfter) {
			return nil
		}
		if latest == nil || notAfter.After(latestNotAfter) {
			latest, latestNotAfter = credential, notAfter
		}
	}
	if latest == nil {
		return nil
	}
	login := &ExpiredLogin{Tenant: tenant, Label: "tenant " + tenant, NotAfter: latestNotAfter}
	login.LoginStep = "Run 'wendy auth login' and sign in to " + login.Label + ", then retry."
	// The context name, organization name and login kind are for the message
	// and the renewal only; the expiry above comes from the dial's snapshot.
	if cfg, err := config.Load(); err == nil {
		if auth := cloudaccess.AuthHoldingCertificate(cfg, *latest); auth != nil {
			login.describe(auth)
		}
	}
	return login
}

func (l *ExpiredLogin) describe(auth *config.AuthConfig) {
	l.Identity = *auth.ConnectionCertificate().LoginIdentity
	l.Context = auth.Name
	if name := CachedCloudOrganizationName(auth); name != "" {
		l.Label = name
	}
	l.Renewable = auth.OAuthIssuer != "" && auth.ServiceAccount == ""
	login := "wendy auth login"
	switch {
	case auth.ServiceAccount != "":
		login = "wendy auth login --service-account <key-file>"
	case auth.CloudGRPC == "api.dev.wendy.sh:443":
		login = "wendy auth login --development"
	}
	l.LoginStep = fmt.Sprintf("Run '%s' and sign in to %s, then retry.", login, l.Label)
}
