package cloudrequest

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

// requestIDServer answers every method with fail (nil = success) and records
// the x-correlation-id each call arrived with.
func requestIDServer(t *testing.T, fail error) (*grpc.ClientConn, *[]string) {
	t.Helper()
	var seen []string
	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		seen = append(seen, md.Get("x-correlation-id")...)
		if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
			return err
		}
		if fail != nil {
			return fail
		}
		return stream.SendMsg(&emptypb.Empty{})
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///cloud", append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	}, RequestIDDialOptions()...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, &seen
}

func TestRequestIDMarksFailedCloudCall(t *testing.T) {
	conn, seen := requestIDServer(t, status.Error(codes.PermissionDenied, "not a member"))
	err := conn.Invoke(context.Background(), "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{})
	if len(*seen) != 1 || (*seen)[0] == "" {
		t.Fatalf("server saw x-correlation-id %q, want one id", *seen)
	}
	if got := RequestID(err); got != (*seen)[0] {
		t.Fatalf("RequestID(err) = %q, want the id Cloud logged, %q", got, (*seen)[0])
	}
	// The error reads and classifies exactly as the call's own status.
	if st, _ := status.FromError(err); st.Code() != codes.PermissionDenied || st.Message() != "not a member" {
		t.Fatalf("status = %v %q, want the call's own", st.Code(), st.Message())
	}
	if err.Error() != status.Error(codes.PermissionDenied, "not a member").Error() {
		t.Fatalf("error text changed: %q", err.Error())
	}

	// Streams report their failure from RecvMsg.
	stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, "/wendycloud.v2.X/Z")
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.SendMsg(&emptypb.Empty{})
	_ = stream.CloseSend()
	err = stream.RecvMsg(&emptypb.Empty{})
	if got := RequestID(err); got == "" || got != (*seen)[1] {
		t.Fatalf("stream RequestID(err) = %q, want %q", got, (*seen)[1])
	}
}

// A signed call puts its signed correlation_id in the context first; the
// call must go out under that id, since Cloud refuses a header that differs.
func TestRequestIDAdoptsTheCallersID(t *testing.T) {
	conn, seen := requestIDServer(t, status.Error(codes.Internal, "boom"))
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-correlation-id", "signed-id")
	err := conn.Invoke(ctx, "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{})
	if len(*seen) != 1 || (*seen)[0] != "signed-id" || RequestID(err) != "signed-id" {
		t.Fatalf("server saw %q, RequestID %q; want signed-id once", *seen, RequestID(err))
	}
}

func TestRequestIDLeavesSuccessAlone(t *testing.T) {
	conn, _ := requestIDServer(t, nil)
	if err := conn.Invoke(context.Background(), "/wendycloud.v2.X/Y", &emptypb.Empty{}, &emptypb.Empty{}); err != nil {
		t.Fatalf("Invoke = %v, want nil", err)
	}
	if RequestID(status.Error(codes.Unavailable, "no id")) != "" {
		t.Fatal("an error from no Cloud call has a request id")
	}
}

// HTTP calls to wendy-auth and pki-core carry a lowercase UUID; a refused one
// is remembered as the last failed call until a later call succeeds.
func TestRequestIDTransportNotesFailedHTTPCall(t *testing.T) {
	var got []string
	status := http.StatusUnauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("x-correlation-id"))
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)

	get := func(header string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		if header != "" {
			req.Header.Set("x-correlation-id", header)
		}
		resp, err := HTTPClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	get("")
	if _, err := uuid.Parse(got[0]); err != nil || got[0] != strings.ToLower(got[0]) {
		t.Fatalf("sent x-correlation-id %q, want a lowercase UUID", got[0])
	}
	if LastFailedRequestID() != got[0] {
		t.Fatalf("LastFailedRequestID() = %q, want the refused call's %q", LastFailedRequestID(), got[0])
	}
	get("supplied-id")
	if got[1] != "supplied-id" || LastFailedRequestID() != "supplied-id" {
		t.Fatalf("supplied id: sent %q, noted %q", got[1], LastFailedRequestID())
	}
	status = http.StatusOK
	get("")
	if LastFailedRequestID() != "" {
		t.Fatalf("a successful call left %q as the last failure", LastFailedRequestID())
	}
}
