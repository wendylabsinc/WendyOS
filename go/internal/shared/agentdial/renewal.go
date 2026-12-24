package agentdial

import (
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// SwitchContextStep is the advice for a certificate rejected by a device in
// org when renewing the current context would not fix it, so recovery says
// what to do instead of spending the wrong session's refresh token
// (WDY-3864). It names the stored context holding the org's certificate,
// preferring the operator session over a legacy one as config.preferAuth
// does. When org is unknown and several contexts hold certificates, it names
// them all rather than guessing. It returns "" when renewing the current
// context is the fix.
func SwitchContextStep(org int32) string {
	cfg, err := config.Load()
	if err != nil {
		return ""
	}
	current, _ := config.ResolveAuth(cfg, "", nil)
	var holder *config.AuthConfig
	var names []string
	for i := range cfg.Auth {
		a := &cfg.Auth[i]
		if len(a.Certificates) == 0 {
			continue
		}
		name := a.Name
		if current != nil && a.Name == current.Name {
			name += " (current)"
		}
		names = append(names, name)
		if org == 0 || a.Certificates[0].OrganizationID != int(org) {
			continue
		}
		if current != nil && a.Name == current.Name {
			return ""
		}
		if holder == nil || (holder.OAuthIssuer == "" && a.OAuthIssuer != "") {
			holder = a
		}
	}
	if holder != nil {
		return fmt.Sprintf("Run 'wendy auth use %s', then 'wendy auth refresh-certs', then retry.", holder.Name)
	}
	if org != 0 || len(names) == 0 || (len(names) == 1 && current != nil) {
		return ""
	}
	return fmt.Sprintf("The device's organization is unknown, so its certificate may be held by any of these contexts: %s. Run 'wendy auth use <context>' for the device's organization if it is not the current one, then 'wendy auth refresh-certs', then retry.", strings.Join(names, ", "))
}

// RefreshCertsStep is the advice for renewing a rejected certificate:
// switchStep from switchContextStep, or a plain refresh of the current context.
func RefreshCertsStep(switchStep string) string {
	if switchStep != "" {
		return switchStep
	}
	return "Run 'wendy auth refresh-certs', then retry."
}
