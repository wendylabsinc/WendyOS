package agentdial

import (
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// CloudGRPCForOrg returns the cloud gRPC endpoint of the auth session that owns
// a certificate for orgID, or "" if none is found. It maps the org carried by
// the verifying mTLS cert back to the cloud host that issued it.
func CloudGRPCForOrg(cfg *config.Config, orgID int) string {
	if orgID <= 0 {
		return ""
	}
	for _, auth := range cfg.Auth {
		for _, c := range auth.Certificates {
			if c.OrganizationID == orgID {
				return auth.CloudGRPC
			}
		}
	}
	return ""
}

// UUID sessions all have org ID zero. Match their tenant, never whichever
// numeric-zero session happens to be first in the saved auth contexts.
func CloudGRPCForIdentity(cfg *config.Config, obs ObservedIdentity) string {
	if obs.Principal == "" {
		return CloudGRPCForOrg(cfg, obs.OrgID)
	}
	identity, err := certs.ParsePrincipal(obs.Principal)
	if err != nil {
		return ""
	}
	for _, auth := range cfg.Auth {
		for _, certificate := range auth.Certificates {
			if certificate.TenantUUID() == identity.TenantUUID {
				return auth.CloudGRPC
			}
		}
	}
	// A legacy operator session can verify a device renewed onto the tenant
	// PKI before that session itself acquires a tenant principal. Preserve its
	// positive numeric-org mapping; org zero never gets this fallback.
	return CloudGRPCForOrg(cfg, obs.OrgID)
}

// ObservedIdentity is what a live connection actually proved about the
// device answering at a hostname. All of it comes from a certificate the CLI
// verified, or — when mTLS is false — from the absence of any certificate at
// all, which is itself the signal enforceDeviceIdentity acts on.
type ObservedIdentity struct {
	// mTLS is true when the connection was authenticated. False means the
	// device answered unauthenticated: it is not provisioned.
	MTLS bool
	// orgID is the organisation of the CLI certificate that authenticated.
	OrgID int
	// assetID is the device's asset id from the verified server cert — the
	// name of its tenant SPIFFE principal, or the legacy
	// "urn:wendy:org:<org>:asset:<assetID>" SAN on an old chain. Empty when the
	// agent's certificate carries no asset identity.
	AssetID string
	// principal is the full tenant SPIFFE principal, when the cert carries one.
	// Recorded into the pin so an unpin can reach the SPKI entry it keys.
	Principal string
	// identityErr records a UUID connection whose verified server identity
	// cannot be bound to its authenticated operator tenant. It must not turn
	// into an org-zero, assetless first-use pin.
	IdentityErr error
}

// PinDiagnostic puts intentional unenrollment and organization changes
// next to the recovery command. The same information is kept in Error() for
// MCP and other callers; only the CLI presentation adds styling.
type PinDiagnostic struct {
	Hostname   string
	Heading    string
	Details    string
	CheckLogin bool
	// changed marks a device that presented a different identity than the
	// saved one. It is explained like an SSH host-key change and can be
	// accepted at an interactive prompt (see acceptChangedIdentity).
	Changed bool
	// keyChanged marks a changed device that presented the saved identity
	// with a different certificate key (the SPKI store's rejection). It is
	// confirmed like any other change; only the wording differs.
	keyChanged bool
	// unenrolled marks a saved device that now answers as not enrolled,
	// confirmed the same way; accepting forgets the saved identity.
	Unenrolled bool
}

const ChangedIdentityStep = "To accept the new identity, run this command once in a terminal and confirm."

// ChangedKeyStep is changedIdentityStep for a changed certificate key.
const ChangedKeyStep = "To accept the new key, run this command once in a terminal and confirm."

// ChangedIdentityExplanation says what a changed device presented and what
// may explain it. keyChanged is the saved identity with a different
// certificate key, which is also what a certificate renewal looks like: the
// agent renews with a fresh key. `wendy discover` shows the same sentences
// (lanIdentityFailure).
func ChangedIdentityExplanation(keyChanged bool) []string {
	if keyChanged {
		return []string{
			"It presented the same identity with a different certificate key than the one this CLI saved for it.",
			"The device may have renewed its certificate, or been reinstalled or re-enrolled, or something else may be answering in its place.",
		}
	}
	return []string{
		"It presented a different identity than the one this CLI saved for it.",
		"The device may have been reinstalled or re-enrolled, or something else may be answering in its place.",
	}
}

// PinStyle supplies optional terminal formatting for pin diagnostics.
type PinStyle struct {
	ErrorMessage, Dim, Command func(string) string
}

// ChangedIdentityWarning is the explanation shown before the confirmation
// prompt, and the body of the refusal when there is no terminal to ask.
func (d PinDiagnostic) ChangedIdentityWarning(style *PinStyle) string {
	heading := fmt.Sprintf("Warning: device %q identity changed.", d.Hostname)
	if d.keyChanged {
		heading = fmt.Sprintf("Warning: device %q certificate key changed.", d.Hostname)
	}
	explanation := ChangedIdentityExplanation(d.keyChanged)
	if d.Unenrolled {
		heading = fmt.Sprintf("Warning: device %q now answers as a device that is not enrolled.", d.Hostname)
		explanation = []string{
			"This CLI saved an enrolled identity for it. It was probably reinstalled or reset, or something else may be answering in its place.",
			"Connecting means an unverified, unencrypted connection, and forgets the saved identity.",
		}
	}
	details := d.Details
	if style != nil {
		heading = style.ErrorMessage(heading)
		detailLines := strings.Split(details, "\n")
		for i, line := range detailLines {
			detailLines[i] = style.Dim(line)
		}
		details = strings.Join(detailLines, "\n")
	}
	lines := append([]string{heading}, explanation...)
	return strings.Join(append(lines, "", details), "\n")
}

func (d PinDiagnostic) Message(style *PinStyle) string {
	if d.Changed || d.Unenrolled {
		step := ChangedIdentityStep
		if d.keyChanged {
			step = ChangedKeyStep
		}
		return d.ChangedIdentityWarning(style) + "\n\n" + step
	}
	heading := d.Heading
	command := "wendy device unpin " + ShellQuoteArg(d.Hostname)
	details := d.Details
	if style != nil {
		heading = style.ErrorMessage(heading)
		command = style.Command(command)
		detailLines := strings.Split(details, "\n")
		for i, line := range detailLines {
			detailLines[i] = style.Dim(line)
		}
		details = strings.Join(detailLines, "\n")
	}
	lines := []string{
		heading,
		"This CLI still remembers its previous enrollment (a local pin).",
		"",
		"If you intentionally unenrolled, reset, reflashed, or changed this device's organization:",
		"  " + command,
		"Then retry your command. Unpinning only clears this CLI's saved device identity.",
		"",
		"If this change was unexpected, keep the pin and verify the device first.",
	}
	if d.CheckLogin {
		lines = append(lines, "Missing organization credentials? Run 'wendy auth login', then retry.")
	}
	return strings.Join(append(lines, "", details), "\n")
}

func RefuseDevicePin(diagnostic PinDiagnostic) error {
	return RefuseDevicePinRefusal(diagnostic)
}

func RefuseDevicePinRefusal(diagnostic PinDiagnostic) *DeviceIdentityRefusalError {
	err := RefuseIdentity("%s", diagnostic.Message(nil))
	err.Diagnostic = &diagnostic
	return err
}

// RefuseChangedIdentity refuses a device whose identity differs from the saved
// one. accept, run only after the user confirms, makes the presented identity
// the saved one; nil means there is nothing that could be saved.
func RefuseChangedIdentity(hostname, details string, accept func() error) *DeviceIdentityRefusalError {
	refusal := RefuseDevicePinRefusal(PinDiagnostic{Hostname: hostname, Details: details, Changed: accept != nil,
		Heading: fmt.Sprintf("Connection blocked: device %q identity changed.", hostname)})
	refusal.Accept = accept
	return refusal
}

// PinMessage is rendered once by the CLI entry point, including when wrapped.
// Rendering here avoids painting the recovery instructions red along with the
// heading, or printing a second copy while the error is propagated.
func (e *DeviceIdentityRefusalError) PinMessage(style *PinStyle) string {
	if e.Diagnostic == nil {
		if style == nil {
			return e.Error()
		}
		return style.ErrorMessage(e.Error())
	}
	return e.Diagnostic.Message(style)
}

// ShellQuoteArg renders s so a copy-paste of the recovery command survives a
// POSIX shell as a single argument. d.hostname can be an mDNS display alias
// copied verbatim from unauthenticated discovery data, so a name like
// `foo; rm -rf ~` must not turn the suggested command into something else, and
// one containing spaces must still reach `device unpin` as one arg (it enforces
// ExactArgs(1)). An ordinary, unsurprising name is left bare.
func ShellQuoteArg(s string) string {
	unsafe := strings.ContainsFunc(s, func(r rune) bool {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return false
		default:
			return !strings.ContainsRune("-_.:/@%+=", r)
		}
	})
	if s != "" && !unsafe {
		return s
	}
	// POSIX single-quoting: everything is literal inside '...', and an embedded
	// single quote is closed, escaped, and reopened.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
