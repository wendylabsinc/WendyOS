package sessionbroker

import (
	"context"
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const operatorErrorDomain = "wendy.sessionbroker"

// These bounded reasons describe local route readiness, not peer trust failures.
const (
	operatorNoPeers       = "OPERATOR_NO_PEERS"
	operatorReconnecting  = "OPERATOR_RECONNECTING"
	operatorTargetPending = "OPERATOR_TARGET_PENDING"
	operatorViewPartial   = "OPERATOR_OBSERVATION_INCOMPLETE"
)

func operatorUnavailable(reason, message string) error {
	st := status.New(codes.Unavailable, message)
	with, err := st.WithDetails(&errdetails.ErrorInfo{Domain: operatorErrorDomain, Reason: reason})
	if err != nil {
		return st.Err()
	}
	return with.Err()
}

// The detached broker can still join after the foreground wait expires.
type operatorJoinPending struct{}

func (operatorJoinPending) Error() string {
	return "timed out waiting for the first authenticated router connection"
}
func (operatorJoinPending) Unwrap() error { return context.DeadlineExceeded }

var errOperatorJoinPending = operatorJoinPending{}

type operatorCarrierPending struct{}

func (operatorCarrierPending) Error() string {
	return "Wendy Net ran out of time checking which connections this computer can use."
}
func (operatorCarrierPending) Unwrap() error { return context.DeadlineExceeded }

var ErrCarrierStartupTimeout = operatorCarrierPending{}

type operatorConnectFailure struct {
	cause           error
	message, advice string
}

func (e *operatorConnectFailure) Error() string {
	// Only render the bounded diagnostic. The underlying probe error may
	// include local paths or untrusted peer text.
	var startup *operatorStartupFailure
	if errors.As(e.cause, &startup) {
		message := startup.Error() + " " + e.message
		if e.advice != "" {
			message += " " + e.advice
		}
		return message
	}
	if errors.Is(e.cause, ErrCarrierStartupTimeout) {
		return "The local Wendy Net service did not report a usable connection in time. " + e.message + " " + e.step()
	}
	return e.message + " " + e.step()
}

func (e *operatorConnectFailure) Unwrap() error { return e.cause }
func (e *operatorConnectFailure) step() string {
	if e.advice != "" {
		return e.advice
	}
	if errors.Is(e.cause, ErrNoReadyCarrier) {
		return carrierRecoveryFor(e.cause)
	}
	if errors.Is(e.cause, ErrCarrierStartupTimeout) {
		return timeoutRecovery
	}
	return "Run 'wendy net connect' to try again."
}

// ErrNoReadyCarrier means every initial attempt finished and none succeeded.
var ErrNoReadyCarrier = errors.New("Wendy Net couldn’t start a network connection on this computer.")

const timeoutRecovery = "Check Wi-Fi, Ethernet or Bluetooth on this computer. Run 'wendy net connect --json' for a longer startup check."

const carrierRecovery = "Connect to Wi-Fi or Ethernet, turn on Bluetooth, or plug in a USB network device. Then run 'wendy net connect' again."

func carrierRecoveryFor(err error) string {
	_, _, reasons := OperatorCarrierChecks(err)
	switch reasons["ble"] {
	case "bluetooth_permission_denied", "bluetooth_restricted", "bluetooth_check_failed":
		return "Restore Bluetooth access or connect via Wi-Fi, Ethernet or USB. Then run 'wendy net connect' again."
	case "bluetooth_unsupported", "bluetooth_no_adapter":
		return "Connect via Wi-Fi, Ethernet or USB, then run 'wendy net connect' again."
	}
	return carrierRecovery
}

var errOperatorProfile = errors.New("Wendy Net couldn’t verify your sign-in on this computer.")

// OperatorRecovery recognizes only explicit local-broker readiness errors.
// Generic Unavailable and authentication/policy failures retain their own class.
// Details survive the private gRPC proxy boundary without matching error text.
func OperatorRecovery(err error) (bool, []string) {
	if operatorPolicyFailure(err) {
		return false, nil
	}
	if errors.Is(err, errOperatorProfile) {
		return false, []string{"Run 'wendy auth login' to sign in to your organization again."}
	}
	var connect *operatorConnectFailure
	if errors.As(err, &connect) && connect.advice != "" {
		return false, []string{connect.advice}
	}
	var startup *operatorStartupFailure
	if errors.As(err, &startup) {
		switch startup.failure.Kind {
		case "checking":
			return true, []string{timeoutRecovery}
		case "no_local_carrier":
			return true, []string{carrierRecoveryFor(err)}
		case "timeout", "connection_closed":
			return true, []string{"Check that the nearby router is on and reachable over the network or Bluetooth. Then try again."}
		case "issuer_chain", "certificate":
			return false, []string{"Check that you selected the right organization and that the router’s clock is correct. If this continues, ask your administrator to check its certificate."}
		case "device_pin":
			return false, []string{"Before reconnecting, ask your administrator to confirm this is the device you expect and why its identity changed."}
		case "attachment_failed":
			if startup.failure.Transport != "" {
				return false, []string{"Check the connection to the device and confirm it belongs to your organization."}
			}
		}
		return false, []string{"Run 'wendy net disconnect', then 'wendy net connect --json' to restart the local service and check startup."}
	}
	if connect != nil {
		return true, []string{connect.step()}
	}
	if errors.Is(err, ErrCarrierStartupTimeout) {
		return true, []string{"Run 'wendy net connect' to try again."}
	}
	if errors.Is(err, ErrNoReadyCarrier) {
		return true, []string{carrierRecoveryFor(err)}
	}
	if errors.Is(err, errOperatorJoinPending) {
		return true, []string{
			"Run 'wendy net topology --local-cli' to see whether the background router has connected.",
			"If there is no connection, check that a router from your organization is reachable over LAN or Bluetooth, then run 'wendy net connect' again.",
		}
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unavailable {
		return false, nil
	}
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.Domain != operatorErrorDomain {
			continue
		}
		switch info.Reason {
		case operatorNoPeers, operatorReconnecting:
			return true, []string{
				"Check that nearby routers are reachable over LAN or Bluetooth and participate in the same Wendy Net organization.",
				"Retry while the local router discovers and reconnects automatically.",
			}
		case operatorTargetPending:
			return true, []string{
				"Wait for a verified route and management address for the device, then retry.",
				"Check that the target is running and participating in the same Wendy Net organization.",
			}
		case operatorViewPartial:
			return false, []string{"Retry discovery or use a direct LAN connection; the incomplete device list cannot establish whether this device is reachable."}
		}
	}
	return false, nil
}

func operatorPolicyFailure(err error) bool {
	if err == nil {
		return false
	}
	if st, ok := status.FromError(err); ok && (st.Code() == codes.Unauthenticated || st.Code() == codes.PermissionDenied) {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range wrapped.Unwrap() {
			if operatorPolicyFailure(inner) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return operatorPolicyFailure(wrapped.Unwrap())
	}
	return false
}
