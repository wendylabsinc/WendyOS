package modelruntime

import (
	"context"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"net"
	"testing"
)

type foxgloveExecTestServer struct {
	agentpb.UnimplementedWendyContainerServiceServer
	exec func(agentpb.WendyContainerService_ExecContainerServer) error
}

func (s *foxgloveExecTestServer) ExecContainer(stream agentpb.WendyContainerService_ExecContainerServer) error {
	return s.exec(stream)
}

func newFoxgloveExecTestClient(t *testing.T, exec func(agentpb.WendyContainerService_ExecContainerServer) error) agentpb.WendyContainerServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	agentpb.RegisterWendyContainerServiceServer(server, &foxgloveExecTestServer{exec: exec})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	conn, err := grpc.NewClient("passthrough:///foxglove-test",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentpb.NewWendyContainerServiceClient(conn)
}
