// Package rpcauth identifies RPC caller-policy refusals across the agent/client boundary.
package rpcauth

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	Domain         = "wendy.dev"
	IdentityDenied = "RPC_IDENTITY_DENIED"
	// Operator certificate refusals of an enrolled device. Old clients print
	// the message; new ones act on the reason. PermissionMetadata names the
	// permission the call needed.
	EntitlementRequired = "ENTITLEMENT_REQUIRED" // no entitled certificate on this connection
	EntitlementDenied   = "ENTITLEMENT_DENIED"   // the certificate grants no such permission here
	EntitlementExpired  = "ENTITLEMENT_EXPIRED"  // the certificate expired
	PermissionMetadata  = "permission"
)

// Denied retains PermissionDenied on the wire while distinguishing caller
// identity policy from application entitlement failures.
func Denied(message string) error {
	return refusal(message, &errdetails.ErrorInfo{Domain: Domain, Reason: IdentityDenied})
}

// Entitlement refuses an operator call for one of the Entitlement* reasons.
func Entitlement(reason, permission, message string) error {
	return refusal(message, &errdetails.ErrorInfo{Domain: Domain, Reason: reason, Metadata: map[string]string{PermissionMetadata: permission}})
}

func refusal(message string, info *errdetails.ErrorInfo) error {
	st := status.New(codes.PermissionDenied, message)
	detailed, err := st.WithDetails(info)
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

func IsIdentityDenied(err error) bool { return Is(err, IdentityDenied) }

// Is reports whether err is a PermissionDenied refusal for reason.
func Is(err error, reason string) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.PermissionDenied {
		return false
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Domain == Domain && info.Reason == reason {
			return true
		}
	}
	return false
}
