package cloudrequest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// No Wendy service sends a request id back, but Cloud, wendy-auth and
// pki-core adopt the caller's x-correlation-id and log the request line under
// it. So every call to them carries one, and a failed call's id is kept for
// support: on the gRPC error itself, and as the last failed call.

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

// RequestID returns the id of the failed gRPC call in err's chain, or "".
func RequestID(err error) string {
	var r *RequestIDError
	if errors.As(err, &r) {
		return r.ID
	}
	return ""
}

// LastFailedRequestID returns the id of the last service call this process
// made if that call failed, or "". It covers HTTP calls, whose errors each
// call site words itself, and gRPC errors flattened to text.
func LastFailedRequestID() string {
	lastFailed.Lock()
	defer lastFailed.Unlock()
	return lastFailed.id
}

// lastFailed is the id of the most recent service call if it failed; any later
// call that succeeds clears it, since a failure followed by success was
// handled. ponytail: one per process, which is one command; a handled failure
// followed by a failure that is no service call (a device, a file) still shows
// this id. Carry the id on each site's error if that misleads support.
var lastFailed struct {
	sync.Mutex
	id string
}

func noteCall(id string, failed bool) {
	lastFailed.Lock()
	defer lastFailed.Unlock()
	lastFailed.id = ""
	if failed {
		lastFailed.id = id
	}
}

// HTTPClient is http.DefaultClient with RequestIDTransport, for calls to
// wendy-auth and pki-core.
var HTTPClient = &http.Client{Transport: RequestIDTransport(nil)}

// RequestIDTransport sends an x-correlation-id on every request through base
// (http.DefaultTransport when nil), adopting one the request or its context
// already has, and notes the id when the request fails or answers 400 or
// above. Responses and errors pass through unchanged.
func RequestIDTransport(base http.RoundTripper) http.RoundTripper {
	return requestIDTransport{base}
}

type requestIDTransport struct{ base http.RoundTripper }

func (t requestIDTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	id := req.Header.Get("x-correlation-id")
	if id == "" {
		var err error
		if id, err = CorrelationID(req.Context()); err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.Header.Set("x-correlation-id", id)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport // read per call, like http.DefaultClient
	}
	resp, err := base.RoundTrip(req)
	noteCall(id, err != nil || resp.StatusCode >= 400)
	return resp, err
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
			err = invoker(ctx, method, req, reply, cc, opts...)
			noteCall(id, err != nil)
			if err != nil {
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
			noteCall(id, err != nil)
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
		noteCall(s.id, true)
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
