package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type runProgressKey struct{}

type mcpRunError struct{ error }

func (e mcpRunError) Unwrap() error         { return e.error }
func (e mcpRunError) RunErrorClass() string { return ErrorClass(e.error) }

// runMCPProject borrows the MCP session's authenticated connection. Like a
// watch cycle it may neither resolve another device nor close this one.
// Keep stdout reserved for JSON-RPC without swapping process-wide descriptors.
func runMCPProject(ctx context.Context, conn *grpcclient.AgentConnection, request deploy.Request) (*deploy.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil || conn.UnverifiedPlaintext() {
		return nil, errors.New("run requires an authenticated device session")
	}
	if request.ProjectPath == "" {
		return nil, errors.New("project path required")
	}
	var result *deploy.Receipt
	opts := runOptions{
		watchTarget: &SelectedDevice{Agent: conn},
		prefix:      request.ProjectPath, buildType: request.BuildType, product: request.Product, service: request.Service,
		yes: true, detach: true, detachedOutput: true, deploy: !request.Start, debug: request.Debug,
		waitReady: request.WaitReady, readinessTimeout: request.ReadinessTimeout,
		issueReceipt: func(r deploy.Receipt) { result = &r },
	}
	if err := validateWaitReadyFlags(opts, false, false); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, detachedJSONRunKey{}, true)
	if request.Progress != nil {
		ctx = context.WithValue(ctx, runProgressKey{}, request.Progress)
	}
	err := runCommand(ctx, opts)
	if err != nil {
		return result, mcpRunError{err}
	}
	return result, nil
}
