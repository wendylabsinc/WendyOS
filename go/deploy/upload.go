package deploy

import (
	"context"
	"errors"
	"io"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// UploadAttempts limits repeated capability probes on broken tunnels.
const UploadAttempts = 3

// TransportDrop identifies errors from an interrupted upload stream.
// Callers must exclude build and preparation failures before applying it.
func TransportDrop(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	dropped := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	for current := err; current != nil; current = errors.Unwrap(current) {
		switch status.Code(current) {
		case codes.Unimplemented:
			return false
		case codes.Unavailable:
			dropped = true
		}
	}
	return dropped
}

// LayerUpload retries only the resumable push phase. Push must query the
// remaining chunks on each attempt. It must never create or start containers.
// Retryable and Reconnect are optional. Reconnect receives the next attempt
// number and returns a live connection on success or no connection on error.
type LayerUpload[C interface {
	comparable
	io.Closer
}] struct {
	Push      func(context.Context, C) ([]*pb.RunContainerLayerHeader, error)
	Retryable func(C, error) bool
	Reconnect func(ctx context.Context, current C, cause error, attempt int) (C, error)
}

// Upload borrows original and closes superseded replacements. The caller owns
// the returned connection even on error and closes it if it differs from
// original. A reconnect may return the same connection after in-place repair.
func (u LayerUpload[C]) Upload(ctx context.Context, original C) (C, []*pb.RunContainerLayerHeader, error) {
	current := original
	if u.Push == nil {
		return current, nil, errors.New("missing layer upload operation")
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return current, nil, err
		}
		headers, err := u.Push(ctx, current)
		if err == nil {
			return current, headers, nil
		}
		if attempt >= UploadAttempts || u.Reconnect == nil || u.Retryable == nil || ctx.Err() != nil || !u.Retryable(current, err) {
			return current, nil, err
		}
		next, err := u.Reconnect(ctx, current, err, attempt+1)
		if err != nil {
			return current, nil, err
		}
		if current != original && current != next {
			_ = current.Close()
		}
		current = next
	}
}
