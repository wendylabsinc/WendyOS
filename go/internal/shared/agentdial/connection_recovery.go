package agentdial

import (
	"errors"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Capture local credential evidence when the dial fails, rather than reading
// mutable configuration while formatting an error. If the device's org is
// known, unrelated sessions cannot establish or disprove its credential expiry.
func expiredClientCertificateReason(org int32, credentials []config.CertificateInfo, now time.Time) string {
	count := 0
	for _, credential := range credentials {
		if org != 0 && credential.OrganizationID != int(org) {
			continue
		}
		count++
		if !CertExpired(credential, now) {
			return ""
		}
	}
	if count == 0 {
		return ""
	}
	return "The available client certificates are expired by this computer's clock. Check this computer's clock before refreshing."
}

// A peer's generic TLS alert (including "expired certificate") describes its
// verdict using its own clock. Only local expiry evidence or a specific missing
// clientAuth capability warrants offering to reissue credentials.
func CertificateRefreshReason(err error) string {
	if rejection, ok := err.(TLSHandshakeRejectedError); ok {
		if rejection.RefreshReason != "" {
			return rejection.RefreshReason
		}
		return CertificateRefreshReason(rejection.Cause)
	}
	if err == nil {
		return ""
	}
	if wrapped, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range wrapped.Unwrap() {
			if reason := CertificateRefreshReason(cause); reason != "" {
				return reason
			}
		}
		return ""
	}
	if cause := errors.Unwrap(err); cause != nil {
		return CertificateRefreshReason(cause)
	}
	if strings.Contains(err.Error(), "certificate is not valid for client authentication") {
		return "The client certificate does not permit client authentication."
	}
	return ""
}

func IsCertRefreshableError(err error) bool { return CertificateRefreshReason(err) != "" }

func tlsRecoveryMessage(err error) string {
	if login := ExpiredLoginFrom(err); login != nil {
		return login.Message() + "\n  " + login.LoginStep
	}
	message := "TLS authentication failed. A wrong device clock or incompatible credentials may be responsible."
	if reason := CertificateRefreshReason(err); reason != "" {
		message = "TLS authentication failed. " + reason
	}
	return message + "\n  " + strings.Join(tlsRecoveryNextSteps(err), "\n  ")
}

func tlsRecoveryNextSteps(err error) []string {
	if login := ExpiredLoginFrom(err); login != nil {
		return []string{login.LoginStep}
	}
	if CertificateRefreshReason(err) != "" {
		var rejection TLSHandshakeRejectedError
		errors.As(err, &rejection)
		return []string{RefreshCertsStep(rejection.SwitchStep)}
	}
	return []string{
		"If the device clock may be wrong, run 'wendy device sync-time' on the same LAN, then retry.",
		"For connection details rerun with WENDY_TLS_DEBUG=1.",
	}
}

func IsClockSkewSuspectError(err error) bool {
	// A pinned device whose candidate walk ended without a connection reports
	// the pinned refusal, which carries no TLS error text. If any address
	// rejected our certificate, that rejection is the same clock signal.
	var unauthenticated *NoAuthenticatedEndpointError
	if errors.As(err, &unauthenticated) && unauthenticated.CertSeen {
		return true
	}
	// Keep the existing bounded recovery attempt for a dial-ladder rejection,
	// even when its final port attempt obscures the original TLS alert.
	return errors.Is(err, ErrTLSHandshakeRejected) || IsTLSCertificateError(err)
}
