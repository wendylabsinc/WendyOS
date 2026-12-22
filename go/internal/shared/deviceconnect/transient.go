package deviceconnect

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrDeviceNotResolved = errors.New("device host not resolved")
	ErrDeviceUnreachable = errors.New("device unreachable")
)

// ConnectionErrorClass classifies typed login, trust and reachability errors.
// Only fixed categories are returned. A missing login or a refused identity
// takes precedence over the failed dial it wraps.
func ConnectionErrorClass(err error) string {
	if err == nil {
		return ""
	}
	var orgMismatch agentdial.OrgMismatchDeviceError
	var agentDown agentdial.AgentNotListeningError
	var noLogin agentdial.MissingLoginError
	switch {
	case errors.Is(err, agentdial.ErrDeviceIdentityRefused):
		return "device_identity_mismatch"
	case errors.As(err, &orgMismatch):
		return "device_org_mismatch"
	case agentdial.ExpiredLoginFrom(err) != nil:
		return "auth_login_expired"
	case errors.Is(err, agentdial.ErrTLSHandshakeRejected):
		return "device_tls_rejected"
	case errors.Is(err, agentdial.ErrProvisionedAgentUnauthorized):
		if agentdial.IsTLSCertificateError(err) {
			return "device_tls_rejected"
		}
		if agentdial.IsReachabilityTimeoutError(err) {
			return "device_unreachable"
		}
		return "device_auth_required"
	case errors.Is(err, ErrDeviceNotResolved):
		return "device_not_resolved"
	// No stored login to try a saved device with. Nothing was dialled, so this
	// is the missing login, not a device that failed to answer.
	case errors.As(err, &noLogin):
		return "auth_required"
	case errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint), errors.Is(err, ErrDeviceUnreachable), errors.As(err, &agentDown):
		return "device_unreachable"
	case errors.Is(err, config.ErrNotLoggedIn):
		return "auth_required"
	case errors.Is(err, config.ErrMultipleSessions):
		return "auth_session_ambiguous"
	}
	return ""
}

// TransientConnectError permits an automatic reconnect only for evidence of
// an offline or unreachable device. A rejected login requires user action.
func TransientConnectError(err error) bool {
	return TransientClass(err, ConnectionErrorClass(err))
}

// TransientClass allows hosts with additional command or selection errors to
// pass their more specific classification before considering network causes.
func TransientClass(err error, class string) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var refused *agentdial.NoAuthenticatedEndpointError
	if errors.As(err, &refused) && (refused.CertSeen || refused.Diagnostic != nil) {
		return false
	}
	switch status.Code(err) {
	case codes.Canceled, codes.Unauthenticated, codes.PermissionDenied:
		return false
	}
	switch class {
	case "device_unreachable", "device_offline":
		return true
	case "":
		var explicit *failure.Error
		if errors.As(err, &explicit) {
			return explicit.Code == failure.NetworkUnavailable && explicit.Remedy == failure.Retry
		}
		return errors.Is(err, context.DeadlineExceeded) || agentdial.IsConnectionRefusedError(err) || agentdial.IsReachabilityTimeoutError(err)
	default:
		return false
	}
}
