package cloudsession

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type oversizedInventory struct {
	cloudpbv2.UnimplementedAssetServiceServer
	stopped chan struct{}
}

func (s *oversizedInventory) ListAssets(_ *cloudpbv2.ListAssetsRequest, stream grpc.ServerStreamingServer[cloudpbv2.ListAssetsResponse]) error {
	for range MaxAssets + 1 {
		if err := stream.Send(&cloudpbv2.ListAssetsResponse{}); err != nil {
			return err
		}
	}
	<-stream.Context().Done()
	close(s.stopped)
	return stream.Context().Err()
}

func TestInventoryLimitCancelsStreamOnBorrowedConnection(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	defer server.Stop()
	inventory := &oversizedInventory{stopped: make(chan struct{})}
	cloudpbv2.RegisterAssetServiceServer(server, inventory)
	go server.Serve(lis)
	conn, err := grpc.NewClient("passthrough:///inventory", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if rows, err := Assets(ctx, conn, "tenant", false, nil); err == nil || !strings.Contains(err.Error(), "more than") || rows != nil {
		t.Fatalf("inventory limit: %v", err)
	}
	select {
	case <-inventory.stopped:
		if ctx.Err() != nil {
			t.Fatal("stream ended only after parent cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server still streaming after limit")
	}
}
