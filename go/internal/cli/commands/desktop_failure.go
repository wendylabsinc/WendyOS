package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// Report structured evidence without exposing login records or diagnostics.
func (e *deviceIdentityRefusalError) RefusedIdentityTarget() string {
	if e.diagnostic != nil {
		return e.diagnostic.hostname
	}
	return ""
}
func (e cloudCertError) CloudCertificateUnauthorized() bool {
	return e.code == cloudpb.CertificateErrorCode_CERTIFICATE_ERROR_UNAUTHORIZED
}
func (e renewUnavailableError) NeedsFreshCertificate() bool { return e.needsFreshCert }
func (orgMismatchDeviceError) OrganizationMismatch()        {}
func (oidcSignInRefusedError) SignInRefused()               {}
func (e tlsHandshakeRejectedError) LoginExpired() bool      { return e.expiredLogin != nil }
func (e tlsHandshakeRejectedError) HandshakeFailure() failure.Info {
	if e.switchStep != "" {
		return failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}
	}
	if e.refreshReason != "" {
		return failure.Info{Code: failure.CredentialsExpired, Remedy: failure.SignIn}
	}
	return failure.Info{Code: failure.SecureConnectionRejected, Remedy: failure.CheckClock}
}
