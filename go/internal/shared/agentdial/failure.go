package agentdial

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

// Report structured evidence without exposing login records or diagnostics.
func (e *DeviceIdentityRefusalError) RefusedIdentityTarget() string {
	if e.Diagnostic != nil {
		return e.Diagnostic.Hostname
	}
	return ""
}

func (OrgMismatchDeviceError) OrganizationMismatch() {}

func (e TLSHandshakeRejectedError) LoginExpired() bool { return e.ExpiredLogin != nil }

func (e TLSHandshakeRejectedError) HandshakeFailure() failure.Info {
	if e.SwitchStep != "" {
		return failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}
	}
	if e.RefreshReason != "" {
		return failure.Info{Code: failure.CredentialsExpired, Remedy: failure.SignIn}
	}
	return failure.Info{Code: failure.SecureConnectionRejected, Remedy: failure.CheckClock}
}
