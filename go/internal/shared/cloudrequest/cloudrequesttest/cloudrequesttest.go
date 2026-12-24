// Package cloudrequesttest stands in for a Wendy service in tests of the
// correlation id wiring: every call fails, and the server records the
// x-correlation-id it received, so a test can check that the failed call's
// error carries that same id.
package cloudrequesttest

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
)

// Recorder is a failing service and the correlation ids it received.
type Recorder struct {
	Addr string // host:port for gRPC, base URL for HTTP
	mu   sync.Mutex
	ids  []string
}

// record notes one call, with "" for a call that carried no id.
func (r *Recorder) record(ids []string) {
	if len(ids) == 0 {
		ids = []string{""}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, ids...)
}

// GRPC starts a plaintext gRPC server, or a TLS one with grpc.Creds in opts,
// that refuses every method.
func GRPC(t testing.TB, opts ...grpc.ServerOption) *Recorder {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &Recorder{Addr: lis.Addr().String()}
	srv := grpc.NewServer(append(opts, grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		r.record(md.Get("x-correlation-id"))
		return status.Error(codes.PermissionDenied, "refused by test server")
	}))...)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return r
}

// HTTP starts an HTTP server that answers every request with code.
func HTTP(t testing.TB, code int) *Recorder {
	t.Helper()
	r := &Recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.record(req.Header.Values("x-correlation-id"))
		http.Error(w, "refused by test server", code)
	}))
	t.Cleanup(srv.Close)
	r.Addr = srv.URL
	return r
}

// Received returns the correlation ids received so far, "" for a call that
// carried none.
func (r *Recorder) Received() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

// Call makes one call on conn, to a method no server implements.
func Call(conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Invoke(ctx, "/wendy.test.Probe/Call", &emptypb.Empty{}, &emptypb.Empty{})
}

// Check fails t unless the server received exactly one call, with a
// correlation id, and err carries that id. It resets the record.
func (r *Recorder) Check(t testing.TB, err error) {
	t.Helper()
	r.mu.Lock()
	ids := r.ids
	r.ids = nil
	r.mu.Unlock()
	got := cloudrequest.ErrorCorrelationID(err)
	if err == nil || len(ids) != 1 || ids[0] == "" || got != ids[0] {
		t.Fatalf("error %v carries correlation id %q; the server received %q", err, got, ids)
	}
}

// CheckNoCall fails t if err carries a correlation id or the server received a
// call: err came from a step that sent nothing.
func (r *Recorder) CheckNoCall(t testing.TB, err error) {
	t.Helper()
	r.mu.Lock()
	ids := r.ids
	r.mu.Unlock()
	if err == nil || len(ids) != 0 || cloudrequest.ErrorCorrelationID(err) != "" {
		t.Fatalf("error %v (correlation id %q), server received %q; want an error that names no id and no call", err, cloudrequest.ErrorCorrelationID(err), ids)
	}
}
