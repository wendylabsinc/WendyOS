package cloudrequest

import (
	"context"
	"net"
	"testing"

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
