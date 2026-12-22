package agentupgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/supervisor"
	"github.com/wendylabsinc/wendy/go/osupdate"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrUnconfirmed means the update stream died before the agent
// reported a verdict. This is NOT a failure signal: the agent restarts itself
// as soon as the committed binary lands, which can tear down the connection
// before its ack reaches us (a mid-send io.EOF is the usual symptom). Callers
// should reconnect and verify what the device now runs instead of aborting.
var ErrUnconfirmed = errors.New("the connection was lost before the agent confirmed the update")

// ErrUploadRefused marks a refusal that resending the same upload cannot fix.
var ErrUploadRefused = errors.New("agent rejected the update")

// Upload streams an agent payload and optional detached signature.
// ErrUnconfirmed means the caller must reconnect to learn the result.
func Upload(ctx context.Context, agentService agentpb.WendyAgentServiceClient, binaryData []byte, sha256Hash string, signature []byte) error {
	stream, err := agentService.UpdateAgent(ctx)
	if err != nil {
		return fmt.Errorf("starting agent update: %w", err)
	}

	if err := osupdate.TransferAgent(stream, binaryData, sha256Hash, signature); err != nil {
		return TerminalError(err)
	}
	return nil
}

// TerminalError maps the update stream's terminal Recv error to
// what the user is told. Transport-level drops (bare io.EOF, Unavailable,
// Canceled) carry no verdict and map to ErrUnconfirmed; a real
// server status is surfaced with its message, with an actionable hint for the
// busy-lock FailedPrecondition: usually another OS or agent update is running,
// but an interrupted update on an older agent can leave the lock held until the
// device is rebooted.
func TerminalError(recvErr error) error {
	if errors.Is(recvErr, io.EOF) {
		return ErrUnconfirmed
	}
	s, ok := status.FromError(recvErr)
	if !ok {
		return fmt.Errorf("receiving update response: %w", recvErr)
	}
	switch s.Code() {
	case codes.Unavailable, codes.Canceled:
		return fmt.Errorf("%w (%s)", ErrUnconfirmed, s.Message())
	case codes.FailedPrecondition:
		// The agent names its own cause here, and most have nothing to do with a
		// half-applied update. Add the reboot hint only where it fits: for the
		// sysext-overlay refusal a reboot is the one action that makes it worse.
		if strings.Contains(s.Message(), "update is already in progress") {
			return fmt.Errorf("%s — another OS or agent update may still be running; wait for it to finish, then retry. "+
				"If this repeats with nothing running, reboot the device, then retry", s.Message())
		}
		switch reason, cause := agentRefusal(s); reason {
		case supervisor.RefusalCheckFailed:
			return &CheckRefusedError{Reason: cause}
		case supervisor.RefusalUpdatesPaused:
			return &UpdatesPausedError{Reason: s.Message()}
		}
		// A status that lost its detail on the way still reads as before.
		if reason, ok := strings.CutPrefix(s.Message(), checkRefusalPrefix); ok {
			return &CheckRefusedError{Reason: reason}
		}
		for _, p := range agentUpdatesPausedPrefixes {
			if strings.HasPrefix(s.Message(), p) {
				return &UpdatesPausedError{Reason: s.Message()}
			}
		}
		return errors.New(s.Message())
	default:
		// ResourceExhausted can also mean temporary load. Only the explicit
		// binary size limit is permanent. Integrity failures can be retried.
		tooLarge := s.Code() == codes.ResourceExhausted && strings.HasPrefix(s.Message(), "update stream exceeds maximum agent binary size")
		if tooLarge || s.Code() == codes.PermissionDenied || s.Code() == codes.Unimplemented {
			return fmt.Errorf("%w: %s", ErrUploadRefused, s.Message())
		}
		return fmt.Errorf("agent rejected the update: %s", s.Message())
	}
}

// agentRefusal reads why the device turned an upload down from the status
// detail, which does not change when either side rewords its message.
func agentRefusal(s *status.Status) (reason, cause string) {
	for _, d := range s.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == supervisor.RefusalDomain {
			cause = info.GetMetadata()[supervisor.RefusalMetaReason]
			if cause == "" {
				cause = s.Message()
			}
			return info.GetReason(), cause
		}
	}
	return "", ""
}
