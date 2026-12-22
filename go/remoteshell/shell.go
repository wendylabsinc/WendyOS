// Package remoteshell handles PTY frames on an already authenticated agent stream.
package remoteshell

import (
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Start builds the first HostShell frame. An empty command tells the
// agent to resolve and run the login shell; a command after `--` runs that argv.
func Start(cmd []string, rows, cols uint32) *agentpb.HostShellRequest {
	return &agentpb.HostShellRequest{RequestType: &agentpb.HostShellRequest_Start_{
		Start: &agentpb.HostShellRequest_Start{
			Command:  cmd,
			TermSize: &agentpb.WindowSize{Rows: rows, Cols: cols},
		},
	}}
}

func Resize(rows, cols uint32) *agentpb.HostShellRequest {
	return &agentpb.HostShellRequest{RequestType: &agentpb.HostShellRequest_Resize{
		Resize: &agentpb.WindowSize{Rows: rows, Cols: cols},
	}}
}

// A clean stream EOF is not a process result: only an explicit exit_code frame
// proves the remote command completed, including for interactive shells.
func Receive(recv func() (*agentpb.HostShellResponse, error), stdout io.Writer) error {
	for {
		resp, rerr := recv()
		if rerr == io.EOF {
			return fmt.Errorf("remote shell ended without an exit code: %w", io.ErrUnexpectedEOF)
		}
		if rerr != nil {
			return rerr
		}
		if len(resp.GetStdoutData()) > 0 {
			if _, err := stdout.Write(resp.GetStdoutData()); err != nil {
				return fmt.Errorf("writing remote shell output: %w", err)
			}
			continue
		}
		if _, ok := resp.GetResponseType().(*agentpb.HostShellResponse_ExitCode); ok {
			if code := resp.GetExitCode(); code != 0 {
				return fmt.Errorf("remote shell exited with code %d", code)
			}
			return nil
		}
	}
}
