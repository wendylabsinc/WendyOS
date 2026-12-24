package commands

import (
	"errors"
	"fmt"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/dialfailure"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func TestDesktopFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want failure.Info
	}{
		{"signed out", config.ErrNotLoggedIn, failure.Info{Code: failure.AuthenticationRequired, Remedy: failure.SignIn}},
		{"choose session", config.ErrMultipleSessions, failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}},
		{"expired login", agentdial.TLSHandshakeRejectedError{ExpiredLogin: &agentdial.ExpiredLogin{}}, failure.Info{Code: failure.CredentialsExpired, Remedy: failure.SignIn}},
		{"local expiry", agentdial.TLSHandshakeRejectedError{RefreshReason: "local credential evidence"}, failure.Info{Code: failure.CredentialsExpired, Remedy: failure.SignIn}},
		{"other account", agentdial.TLSHandshakeRejectedError{RefreshReason: "expired", SwitchStep: "select correct account"}, failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}},
		{"peer expiry is not local expiry", agentdial.NewTLSHandshakeRejectedError(errors.New("remote error: tls: expired certificate")), failure.Info{Code: failure.SecureConnectionRejected, Remedy: failure.CheckClock}},
		{"org", agentdial.OrgMismatchDeviceError{}, failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}},
		{"cloud certificate", cloudCertError{code: cloudpb.CertificateErrorCode_CERTIFICATE_ERROR_UNAUTHORIZED}, failure.Info{Code: failure.AuthenticationRequired, Remedy: failure.SignIn}},
		{"untyped diagnostic", errors.New("The available client certificates are expired"), failure.Info{Code: failure.Unknown, Remedy: failure.None}},
		// DesktopNearby joins the browse error with its other sources' errors.
		{"denied browse", errors.Join(fmt.Errorf("%w (dns-sd error -65570)", discovery.ErrLocalNetworkDenied), errors.New("no Lite devices")), failure.Info{Code: failure.LocalNetworkDenied, Remedy: failure.OpenNetworkSettings}},
		{"denial text is not evidence", errors.New("local network access denied"), failure.Info{Code: failure.Unknown, Remedy: failure.None}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialfailure.Describe(fmt.Errorf("wrapped: %w", tc.err)); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
