package enrollment_test

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/enrollment"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestReadEnrollmentWithoutCLI(t *testing.T) {
	for _, tc := range []struct {
		code  codes.Code
		calls int
	}{{codes.Unimplemented, 2}, {codes.PermissionDenied, 1}, {codes.Unavailable, 1}} {
		t.Run(tc.code.String(), func(t *testing.T) {
			calls := 0
			conn, err := grpc.NewClient("passthrough:///example", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(func(_ context.Context, method string, req, out any, _ *grpc.ClientConn, _ grpc.UnaryInvoker, _ ...grpc.CallOption) error {
				calls++
				if _, ok := req.(*pb.IsProvisionedRequest); ok {
					return status.Error(tc.code, "fixture")
				}
				return nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			got, err := enrollment.Read(t.Context(), conn, nil)
			if got != nil || err == nil || calls != tc.calls {
				t.Fatalf("incomplete or failed status must remain unknown: %+v, err=%v, calls=%d", got, err, calls)
			}
		})
	}
}
