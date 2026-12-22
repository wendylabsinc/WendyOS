package ros2

import (
	"context"
	"fmt"
	"io"
	"strings"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// ExecStream is the minimal interface consumed by DrainExec, matching
// grpc.ServerStreamingClient[agentpbv2.ROS2ExecOutput].
type ExecStream interface {
	Recv() (*agentpbv2.ROS2ExecOutput, error)
}

// DrainExec reads all messages from stream until io.EOF, forwarding
// stdout chunks to stdout and stderr chunks to stderr.  It returns an error if:
//   - the stream closes without a terminal ExitCode frame ("stream ended before
//     exit status"), which indicates a truncated or aborted stream; or
//   - the last ExitCode frame reports a non-zero code.
//
// It never early-returns on a non-zero code — trailing output is drained first.
// If ctx is cancelled (e.g. ctrl-c) and Recv returns any error, DrainExec
// returns nil — the same clean-stop behaviour as EchoTopic and MonitorHz.
func DrainExec(ctx context.Context, stream ExecStream, args []string, stdout, stderr io.Writer) error {
	var (
		sawExitFrame bool
		lastCode     int32
	)
	for {
		msg, rerr := stream.Recv()
		if rerr != nil {
			if ctx.Err() != nil {
				return nil // user cancelled (ctrl-c) — clean stop, like echo/hz
			}
			if rerr == io.EOF {
				break // normal end — evaluate the exit-frame contract below
			}
			return rerr
		}
		if len(msg.GetStdout()) > 0 {
			if _, err := stdout.Write(msg.GetStdout()); err != nil {
				return fmt.Errorf("writing ROS 2 output: %w", err)
			}
		}
		if len(msg.GetStderr()) > 0 {
			if _, err := stderr.Write(msg.GetStderr()); err != nil {
				return fmt.Errorf("writing ROS 2 diagnostic: %w", err)
			}
		}
		if msg.ExitCode != nil {
			sawExitFrame = true
			lastCode = *msg.ExitCode
		}
	}
	if !sawExitFrame {
		return fmt.Errorf("ros2 %s: stream ended before exit status", strings.Join(args, " "))
	}
	if lastCode != 0 {
		return fmt.Errorf("ros2 %s exited with code %d", strings.Join(args, " "), lastCode)
	}
	return nil
}
