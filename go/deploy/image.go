package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrIncomplete means the agent ended a creation stream without a receipt.
// The caller must inspect the target before retrying a possible mutation.
var ErrIncomplete = errors.New("creating container: progress stream ended without completion")

// Creation controls progress delivery. Callbacks run synchronously on the
// calling goroutine. A nil Progress uses the unary create operation.
type Creation struct {
	Progress func(*pb.CreateContainerProgress)
	Legacy   func()
}

// Create deploys an image to a caller-selected agent without starting it.
// Only fall back to the legacy RPC when the agent does not implement progress
// and has not reported any work. Never replay an interrupted deployment.
func Create(ctx context.Context, service pb.WendyContainerServiceClient, request *pb.CreateContainerRequest, opts Creation) (*pb.CreateContainerResponse, error) {
	if service == nil || strings.TrimSpace(request.GetAppName()) == "" {
		return nil, errors.New("a container service and application name are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Progress != nil {
		progressCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := service.CreateContainerWithProgress(progressCtx, request)
		received := false
		for err == nil {
			var msg *pb.CreateContainerProgressResponse
			msg, err = stream.Recv()
			if err == io.EOF {
				return nil, ErrIncomplete
			}
			if err != nil {
				break
			}
			received = true
			if complete := msg.GetCompleted(); complete != nil {
				return complete, nil
			}
			if progress := msg.GetProgress(); progress != nil {
				opts.Progress(progress)
			}
		}
		if received || status.Code(err) != codes.Unimplemented {
			return nil, err
		}
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if opts.Legacy != nil {
			opts.Legacy()
		}
	}
	return service.CreateContainer(ctx, request)
}

// Start opens the agent stream and waits for its Started acknowledgement.
// On success callers own further output and must cancel ctx when finished.
// Start preserves the policy chosen at creation time.
func Start(ctx context.Context, service pb.WendyContainerServiceClient, app string) (StartStream, error) {
	if service == nil || strings.TrimSpace(app) == "" {
		return nil, errors.New("a container service and application name are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := service.StartContainer(ctx, &pb.StartContainerRequest{AppName: app})
	if err != nil {
		return nil, err
	}
	if err = AwaitStarted(stream); err != nil {
		return nil, fmt.Errorf("waiting for container start: %w", err)
	}
	return stream, nil
}

// Options controls a detached image deployment. Ready is optional. If set,
// it must honor its context and check the application on the selected agent.
// Use WaitReady to poll a probe or provide a deployment-specific check.
type Options struct {
	Creation
	Ready func(context.Context) error
}

// Run creates and starts a prebuilt image. An acknowledgement alone is not a
// readiness check. A failed check leaves the application running. The caller
// retains its agent connection and decides whether to retry or stop the app.
func Run(ctx context.Context, service pb.WendyContainerServiceClient, request *pb.CreateContainerRequest, opts Options) (Receipt, error) {
	r := Receipt{App: request.GetAppName(), Status: "failed", Readiness: "not_checked"}
	if _, err := Create(ctx, service, request, opts.Creation); err != nil {
		return r, fmt.Errorf("creating container: %w", err)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := Start(streamCtx, service, r.App)
	if err != nil {
		return r, fmt.Errorf("starting container: %w", err)
	}
	r.Status = "started"
	if opts.Ready == nil {
		return r, nil
	}
	// Keep reading while checking readiness so output backpressure cannot
	// block the process before it has opened the application port.
	go Drain(stream)
	if err := opts.Ready(ctx); err != nil {
		r.Status, r.Readiness = "not_ready", "failed"
		return r, err
	}
	r.Status, r.Readiness = "ready", "passed"
	return r, nil
}

// Drain discards output until the agent closes the stream or its RPC is cancelled.
func Drain(stream StartStream) {
	for {
		if _, err := stream.Recv(); err != nil {
			return
		}
	}
}
