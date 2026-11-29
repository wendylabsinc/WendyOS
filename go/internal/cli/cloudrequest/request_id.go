package cloudrequest

import (
	"context"
	"errors"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Cloud never sends a request id back, but it adopts the caller's
// x-correlation-id and logs its request line under it. So every Cloud call
// carries one, and a failed call's error remembers it for support.

// RequestIDError is a failed Cloud call and the id it was sent under. Its text
// is the call's own, so nothing that reads err.Error() changes; the id is
// shown only where the error reaches a person.
type RequestIDError struct {
	Err error
	ID  string
}

func (e *RequestIDError) Error() string { return e.Err.Error() }
func (e *RequestIDError) Unwrap() error { return e.Err }

// GRPCStatus keeps status.FromError returning the call's own status: without
// it the wrapped path would replace the message with the full error text.
func (e *RequestIDError) GRPCStatus() *status.Status { return status.Convert(e.Err) }

// RequestID returns the id of the failed Cloud call in err's chain, or "".
func RequestID(err error) string {
	var r *RequestIDError
	if errors.As(err, &r) {
		return r.ID
	}
	return ""
}

// RequestIDDialOptions sends an x-correlation-id on every call of a Cloud
// connection (adopting one already in the context, as signed calls do) and
// marks a failed call's error with it. Install it after DPoP so a token
// refresh failure, which sends nothing, is not marked.
func RequestIDDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx, id, err := withCorrelationID(ctx)
			if err != nil {
				return err
			}
			if err := invoker(ctx, method, req, reply, cc, opts...); err != nil {
				return &RequestIDError{Err: err, ID: id}
			}
			return nil
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			ctx, id, err := withCorrelationID(ctx)
			if err != nil {
				return nil, err
			}
			stream, err := streamer(ctx, desc, cc, method, opts...)
			if err != nil {
				return nil, &RequestIDError{Err: err, ID: id}
			}
			return &requestIDStream{ClientStream: stream, id: id}, nil
		}),
	}
}

// requestIDStream marks a stream's failure, which gRPC reports from RecvMsg.
type requestIDStream struct {
	grpc.ClientStream
	id string
}

func (s *requestIDStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil && err != io.EOF {
		return &RequestIDError{Err: err, ID: s.id}
	}
	return err
}

func withCorrelationID(ctx context.Context) (context.Context, string, error) {
	id, err := CorrelationID(ctx)
	if err != nil {
		return nil, "", err
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set("x-correlation-id", id)
	return metadata.NewOutgoingContext(ctx, md), id, nil
}
