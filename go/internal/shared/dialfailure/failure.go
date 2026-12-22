// Package dialfailure translates structured connection evidence into client recovery actions.
package dialfailure

import (
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Describe retains the evidence collected during dialing. In particular,
// a peer's generic TLS alert does not establish that our login has expired.
func Describe(err error) failure.Info {
	var explicit *failure.Error
	if errors.As(err, &explicit) {
		return explicit.Info
	}
	// A denied browse is the platform's own answer, not a guess from its text.
	if errors.Is(err, discovery.ErrLocalNetworkDenied) {
		return failure.Info{Code: failure.LocalNetworkDenied, Remedy: failure.OpenNetworkSettings}
	}
	var rejected interface {
		LoginExpired() bool
		HandshakeFailure() failure.Info
	}
	var refused interface{ SignInRefused() }
	hasRejection := errors.As(err, &rejected)
	if (hasRejection && rejected.LoginExpired()) || errors.As(err, &refused) {
		return failure.Info{Code: failure.CredentialsExpired, Remedy: failure.SignIn}
	}
	if errors.Is(err, config.ErrNotLoggedIn) {
		return failure.Info{Code: failure.AuthenticationRequired, Remedy: failure.SignIn}
	}
	if errors.Is(err, config.ErrMultipleSessions) {
		return failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}
	}
	if UnauthenticatedCloud(err) {
		return failure.Info{Code: failure.AuthenticationRequired, Remedy: failure.SignIn}
	}
	var org interface{ OrganizationMismatch() }
	if errors.As(err, &org) {
		return failure.Info{Code: failure.AccountMismatch, Remedy: failure.ChooseAccount}
	}
	var refusal identityRefusal
	var identity *certs.IdentityMismatchError
	var pin *devicepin.PinMismatchError
	var blocking certs.BlockingPinError
	if errors.As(err, &refusal) || errors.As(err, &identity) || errors.As(err, &pin) || errors.As(err, &blocking) {
		return failure.Info{Code: failure.IdentityMismatch, Remedy: failure.ReviewIdentity}
	}
	if hasRejection {
		return rejected.HandshakeFailure()
	}
	return failure.Describe(err)
}

type identityRefusal interface{ RefusedIdentityTarget() string }

// PinRecovery returns the exact target of the CLI's unpin advice. Never
// infer a trust-reset action from an arbitrary connection error's text.
func PinRecovery(err error) string {
	var refusal identityRefusal
	if !errors.As(err, &refusal) {
		return ""
	}
	var mismatch *devicepin.PinMismatchError
	if errors.As(err, &mismatch) {
		return mismatch.Key
	}
	return refusal.RefusedIdentityTarget()
}

// UnauthenticatedCloud reports whether err means the caller's stored
// identity is no longer usable and logging in again is the remedy. It matches
// the gRPC Unauthenticated status code (transport-level rejection), the
// structured CertificateError unauthorized code carried in a response body, and
// a pki-core renewal refusal that only a freshly minted certificate resolves.
func UnauthenticatedCloud(err error) bool {
	if err == nil {
		return false
	}
	var ce interface{ CloudCertificateUnauthorized() bool }
	if errors.As(err, &ce) {
		return ce.CloudCertificateUnauthorized()
	}
	// pki-core reports the same situation as a renewal refusal: the lineage is
	// spent, gone, or was never its own, and only a fresh mint replaces it.
	var ru interface{ NeedsFreshCertificate() bool }
	if errors.As(err, &ru) {
		return ru.NeedsFreshCertificate()
	}
	// Unwrap toward a gRPC status; status.FromError does not unwrap %w chains on
	// every grpc-go version, so walk the chain ourselves.
	for e := err; e != nil; e = errors.Unwrap(e) {
		if se, ok := e.(interface{ GRPCStatus() *status.Status }); ok {
			return se.GRPCStatus().Code() == codes.Unauthenticated
		}
	}
	return false
}
