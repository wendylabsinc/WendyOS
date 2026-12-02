package operatorpermission

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/rpcauth"
	"go.uber.org/zap"
)

// Policy is immutable after construction. Audit is the staged rollout default;
// enforce must be selected explicitly on each enrolled agent.
type Policy struct {
	Enforce    bool
	Scope      certs.Scope
	DeviceUUID string
	Logger     *zap.Logger
	Now        func() time.Time
}

// DefaultMode applies when WENDY_OPERATOR_PERMISSIONS is unset. A device
// overrides it in its agent environment (/etc/default/wendy-agent); an
// explicit value keeps winning when this default changes.
const DefaultMode = "audit"

// FromTLS refuses an unknown mode, so the listener it guards does not start.
func FromTLS(cfg *tls.Config, logger *zap.Logger) (*Policy, error) {
	mode := os.Getenv("WENDY_OPERATOR_PERMISSIONS")
	if mode == "" {
		mode = DefaultMode
	}
	if mode != "audit" && mode != "enforce" {
		return nil, fmt.Errorf("WENDY_OPERATOR_PERMISSIONS is %q; set it to audit or enforce", mode)
	}
	if cfg == nil || len(cfg.Certificates) == 0 || len(cfg.Certificates[0].Certificate) == 0 {
		return nil, fmt.Errorf("operator policy requires the device certificate")
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		return nil, err
	}
	id, found, err := certs.IdentityFromCert(leaf)
	if err != nil || !found {
		return nil, fmt.Errorf("operator policy requires a device identity")
	}
	p := &Policy{Enforce: mode == "enforce", Scope: id.Scope(), Logger: logger, Now: cfg.Time}
	// Current mesh identities use the Cloud device UUID. Do not interpret legacy
	// PKI device names or numeric asset IDs as a Cloud UUID.
	if device, err := meshid.DeviceFromPrincipal(id.Principal); err == nil {
		p.DeviceUUID = device.UUID().String()
	}
	return p, nil
}

// CheckRPC checks a gRPC call: the discovery set needs only an operator of
// the device tenant, every other method the permission of the enrolled table.
func (p *Policy) CheckRPC(leaf *x509.Certificate, method string) error {
	return p.check(leaf, RPCPermission(method), method, Discovery(method))
}

// Check accepts a verified leaf. Metadata and response entitlement lists are
// never consulted. The extension itself is the offline authorization evidence.
func (p *Policy) Check(leaf *x509.Certificate, permission, operation string) error {
	return p.check(leaf, permission, operation, false)
}

func (p *Policy) check(leaf *x509.Certificate, permission, operation string, identityOnly bool) error {
	err := p.decide(leaf, permission, identityOnly)
	if err == nil {
		return nil
	}
	if p.Logger != nil {
		serial := ""
		if leaf != nil && leaf.SerialNumber != nil {
			serial = leaf.SerialNumber.String()
		}
		p.Logger.Warn("operator permission denied", zap.String("serial", serial), zap.String("device", p.DeviceUUID), zap.String("operation", operation), zap.String("permission", permission), zap.Bool("enforced", p.Enforce), zap.Error(err))
	}
	if p.Enforce {
		return err
	}
	return nil
}

func (p *Policy) Decide(leaf *x509.Certificate, permission string) error {
	return p.decide(leaf, permission, false)
}

// Expired is the refusal for a call or stream that outlived its certificate.
func Expired(permission string) error {
	return rpcauth.Entitlement(rpcauth.EntitlementExpired, permission, "Your access ended when the certificate expired. Run the command again.")
}

func required(permission string) error {
	return rpcauth.Entitlement(rpcauth.EntitlementRequired, permission, fmt.Sprintf("This device needs an entitled certificate for %s. Update the Wendy CLI and run the command again.", permission))
}

func denied(permission string) error {
	return rpcauth.Entitlement(rpcauth.EntitlementDenied, permission, fmt.Sprintf("Your certificate does not grant %s on this device. Ask an organization Owner or Admin to give you a device role that includes it (Console → Access → Grant access).", permission))
}

// decide expects a leaf the TLS handshake verified. That handshake checked
// NotBefore under the device's clock floor; checking it again with the bare
// clock would refuse what TLS admitted on a device whose clock is behind, so
// only NotAfter is checked here, on the same base clock as TLS.
func (p *Policy) decide(leaf *x509.Certificate, permission string, identityOnly bool) error {
	if leaf == nil {
		return required(permission)
	}
	id, found, err := certs.IdentityFromCert(leaf)
	if err != nil || !found || id.EntityType != certs.EntityUser || !p.Scope.Known() || !id.Scope().Matches(p.Scope) {
		return rpcauth.Denied("operator must belong to the device tenant")
	}
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	if !now.Before(leaf.NotAfter) {
		return Expired(permission)
	}
	if identityOnly {
		return nil
	}
	if permission == Denied {
		return rpcauth.Entitlement(rpcauth.EntitlementDenied, permission, "This operation is not available on an enrolled device.")
	}
	claims, present, err := Parse(leaf)
	if err != nil {
		return denied(permission)
	}
	if !present {
		return required(permission)
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > 15*time.Minute {
		return denied(permission)
	}
	if !Allows(claims, permission, p.DeviceUUID) {
		return denied(permission)
	}
	return nil
}
