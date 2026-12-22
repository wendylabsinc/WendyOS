// Package osupdate implements device update stream handling and post-reboot
// evidence checks. Callers own dialing, restart policy and user interaction.
package osupdate

import (
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"io"
)

// ErrLostAfterInstall is a possible reboot, not proof of a successful update.
var ErrLostAfterInstall = errors.New("OS update stream lost after the install finished")

// ErrMissingCompletion indicates a clean EOF without a terminal frame.
var ErrMissingCompletion = fmt.Errorf("OS update stream ended without completion: %w", io.ErrUnexpectedEOF)

type Failed struct{ Message string }

func (f *Failed) Error() string { return fmt.Sprintf("update failed: %s", f.Message) }

// Receive stops immediately on completion so the caller can cancel the RPC
// and release the rebooting agent. A nil callback suppresses progress.
func Receive(stream agentpb.WendyAgentService_UpdateOSClient, onProgress func(string, int32)) (*agentpb.UpdateOSResponse_Completed, error) {
	installed := false
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return nil, ErrMissingCompletion
		}
		if err != nil {
			if installed && status.Code(err) == codes.Unavailable {
				return nil, fmt.Errorf("%w: %w", ErrLostAfterInstall, err)
			}
			return nil, err
		}
		if progress := resp.GetProgress(); progress != nil {
			if onProgress != nil {
				onProgress(progress.GetPhase(), progress.GetPercent())
			}
			if phase := progress.GetPhase(); phase == "done" || phase == "finalizing" {
				installed = true
			}
		}
		if done := resp.GetCompleted(); done != nil {
			return done, nil
		}
		if failed := resp.GetFailed(); failed != nil {
			return nil, &Failed{Message: failed.GetErrorMessage()}
		}
	}
}

// TransferAgent sends the image and detached signature. A terminal transport
// error is returned intact so callers can check the version after restarting.
func TransferAgent(stream agentpb.WendyAgentService_UpdateAgentClient, binaryData []byte, sha256Hash string, signature []byte) error {
	// Send errors are deliberately not returned: gRPC surfaces any broken
	// stream as a bare io.EOF from Send whatever the real cause, and the agent
	// may still have received everything (it commits and restarts, dropping
	// the transport under us). The stream's terminal status from Recv is the
	// authoritative outcome, so always drain it.
	_ = sendAgent(stream, binaryData, sha256Hash, signature)

	for {
		resp, recvErr := stream.Recv()
		if recvErr != nil {
			return recvErr
		}
		if resp.GetUpdated() != nil {
			return nil
		}
	}
}

func sendAgent(stream agentpb.WendyAgentService_UpdateAgentClient, binaryData []byte, sha256Hash string, signature []byte) error {
	const chunkSize = 64 * 1024
	for offset := 0; offset < len(binaryData); offset += chunkSize {
		end := offset + chunkSize
		if end > len(binaryData) {
			end = len(binaryData)
		}

		if err := stream.Send(&agentpb.UpdateAgentRequest{
			RequestType: &agentpb.UpdateAgentRequest_Chunk_{
				Chunk: &agentpb.UpdateAgentRequest_Chunk{
					Data: binaryData[offset:end],
				},
			},
		}); err != nil {
			return err
		}
	}

	if err := stream.Send(&agentpb.UpdateAgentRequest{
		RequestType: &agentpb.UpdateAgentRequest_Control{
			Control: &agentpb.UpdateAgentRequest_ControlCommand{
				Command: &agentpb.UpdateAgentRequest_ControlCommand_Update_{
					Update: &agentpb.UpdateAgentRequest_ControlCommand_Update{
						Sha256:    sha256Hash,
						Signature: signature,
					},
				},
			},
		},
	}); err != nil {
		return err
	}

	return stream.CloseSend()
}
