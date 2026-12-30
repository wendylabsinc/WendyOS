// Package buildprocess bounds the lifetime of external builders when a server
// runs a project in-process. Ordinary CLI children inherit CLI supervision.
package buildprocess

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

type supervisionKey struct{}

// WithSupervision requests a separate cancellable tree for each builder.
func WithSupervision(ctx context.Context) context.Context {
	return context.WithValue(ctx, supervisionKey{}, true)
}

// Run runs a command created with exec.CommandContext.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	return execute(ctx, cmd, cmd.Run)
}

// CombinedOutput is the supervised counterpart of exec.Cmd.CombinedOutput.
func CombinedOutput(ctx context.Context, cmd *exec.Cmd) (out []byte, err error) {
	err = execute(ctx, cmd, func() error { out, err = cmd.CombinedOutput(); return err })
	return
}

// Output is the supervised counterpart of exec.Cmd.Output.
func Output(ctx context.Context, cmd *exec.Cmd) (out []byte, err error) {
	err = execute(ctx, cmd, func() error { out, err = cmd.Output(); return err })
	return
}

func execute(ctx context.Context, cmd *exec.Cmd, run func() error) error {
	if ctx.Value(supervisionKey{}) != true {
		return run()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	configure(cmd)
	// An inherited pipe must not hold Wait open after the builder exits.
	if cmd.WaitDelay <= 0 || cmd.WaitDelay > 2*time.Second {
		cmd.WaitDelay = 2 * time.Second
	}
	err := run()
	if cmd.Process != nil {
		reap(cmd)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	return err
}
