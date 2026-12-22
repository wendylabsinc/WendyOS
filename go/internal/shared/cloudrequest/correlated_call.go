package cloudrequest

import (
	"context"
	"errors"
	"io"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Cloud, wendy-auth and pki-core adopt the caller's x-correlation-id and log
// their request line under it, but none sends it back. So every call to them
// carries one, and a failed call's error carries the id it was sent under, for
// support. It is the correlation id of the whole chain, not an id one
// service mints for itself.

// CorrelatedError is a failed call and the correlation id it was sent under.
// Its text is the call's own, so nothing that reads err.Error() changes; the
// id is shown only where the error reaches a person.
type CorrelatedError struct {
	Err error
	ID  string
}

func (e *CorrelatedError) Error() string { return e.Err.Error() }
func (e *CorrelatedError) Unwrap() error { return e.Err }

// correlatedStatusError is a failed gRPC call's CorrelatedError. Its
// GRPCStatus keeps status.FromError returning the call's own status (the
// wrapped path would replace its message with the full error text). An HTTP
// call's CorrelatedError has no GRPCStatus, so in an errors.Join it cannot
// hide a gRPC error that follows it.
type correlatedStatusError struct{ *CorrelatedError }

func (e correlatedStatusError) Unwrap() error { return e.CorrelatedError }

func (e correlatedStatusError) GRPCStatus() *status.Status {
	s, _ := status.FromError(e.Err)
	return s
}

func correlatedRPCError(err error, id string) error {
	return correlatedStatusError{&CorrelatedError{Err: err, ID: id}}
}

// ErrorCorrelationID returns the correlation id of the failed call in err's
// chain, or "".
func ErrorCorrelationID(err error) string {
	var c *CorrelatedError
	if errors.As(err, &c) {
		return c.ID
	}
	return ""
}

// Correlate marks err, which a call site built from resp, with the correlation
// id resp's request was sent under. It returns err unchanged when err is nil
// or the request carried no id.
func Correlate(resp *http.Response, err error) error {
	if err == nil || resp == nil || resp.Request == nil {
		return err
	}
	if id := resp.Request.Header.Get("x-correlation-id"); id != "" {
		return &CorrelatedError{Err: err, ID: id}
	}
	return err
}

// HTTPClient is http.DefaultClient with CorrelationIDTransport, for calls to
// wendy-auth and pki-core.
var HTTPClient = &http.Client{Transport: CorrelationIDTransport(nil)}

// CorrelationIDTransport sends an x-correlation-id on every request through
// base (http.DefaultTransport when nil), adopting one the request or its
// context already has. Call sites mark their errors with Correlate.
func CorrelationIDTransport(base http.RoundTripper) http.RoundTripper {
	return correlationIDTransport{base}
}

type correlationIDTransport struct{ base http.RoundTripper }

func (t correlationIDTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only the host the call was made to gets an id: a redirect elsewhere may
	// leave our services, and so may every hop after it, even back to one host.
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	if first.URL.Host != req.URL.Host {
		if req.Header.Get("x-correlation-id") != "" { // copied by the client from the first request
			req = req.Clone(req.Context())
			req.Header.Del("x-correlation-id")
		}
	} else if req.Header.Get("x-correlation-id") == "" {
		id, err := CorrelationID(req.Context())
		if err != nil {
			if req.Body != nil {
				req.Body.Close() // RoundTripper contract, even on error
			}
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
	if resp != nil {
		resp.Request = req // what Correlate reads, whatever base did
	}
	return resp, err
}

// CorrelationIDDialOptions sends an x-correlation-id on every call of a Cloud
// connection (adopting one already in the context, as signed calls do) and
// marks a failed call's error with it. Install it after DPoP so a token
// refresh failure, which sends nothing, is not marked.
func CorrelationIDDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx, id, err := withCorrelationID(ctx)
			if err != nil {
				return err
			}
			if err := invoker(ctx, method, req, reply, cc, opts...); err != nil {
				return correlatedRPCError(err, id)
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
				return nil, correlatedRPCError(err, id)
			}
			return &correlatedStream{ClientStream: stream, id: id}, nil
		}),
	}
}

// correlatedStream marks a stream's failure, which gRPC reports from RecvMsg.
type correlatedStream struct {
	grpc.ClientStream
	id string
}

func (s *correlatedStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil && err != io.EOF {
		return correlatedRPCError(err, s.id)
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
