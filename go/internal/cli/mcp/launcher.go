// Package mcp owns process startup for command-line MCP hosts.
package mcp

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/analytics"
)

// Launch starts the same CLI executable and cancels its process group when
// the request ends. The protocol server supplies routing and bounded sinks.
func Launch(ctx context.Context, args, env []string, stdout, stderr io.Writer) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	configureRunProcess(cmd)
	cmd.Env = env
	cmd.Env = append(cmd.Env, "WENDY_TELEMETRY_ATTEMPT_ID="+analytics.AttemptID(ctx), "WENDY_TELEMETRY_ENTRYPOINT=mcp")
	// Bound pipe cleanup if a descendant build process outlives the CLI.
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err = cmd.Start(); err != nil {
		return err
	}
	unpin := pinRunProcess(cmd)
	release := stopRunOnCancel(ctx, cmd)
	err = cmd.Wait()
	release()
	unpin()
	if ctx.Err() != nil {
		// Reap build descendants (docker, buildx, swift) the CLI left behind.
		reapRunGroup(cmd)
	} else if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The CLI succeeded; a descendant merely kept the output pipe open.
		err = nil
	}
	return err
}
