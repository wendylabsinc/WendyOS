package agentroute

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type versionClient struct {
	pb.WendyAgentServiceClient
	err error
}

func (c versionClient) GetAgentVersion(context.Context, *pb.GetAgentVersionRequest, ...grpc.CallOption) (*pb.GetAgentVersionResponse, error) {
	return &pb.GetAgentVersionResponse{}, c.err
}

type closed chan struct{}

func (c closed) Close() error { close(c); return nil }

func TestRedialProbesAndClosesStaleAgent(t *testing.T) {
	lost := make(closed)
	attempts := 0
	conn, err := AfterRestart(t.Context(), time.Second, time.Second, 0, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		attempts++
		if attempts == 1 {
			c := &grpcclient.AgentConnection{AgentService: versionClient{err: errors.New("not ready")}}
			c.AddCloser(lost)
			return c, nil
		}
		return &grpcclient.AgentConnection{AgentService: versionClient{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := conn.CachedAgentVersion(); !ok || attempts != 2 {
		t.Fatalf("unverified winner after %d attempts", attempts)
	}
	select {
	case <-lost:
	default:
		t.Fatal("stale channel leaked")
	}
}

func TestCancelledRestartSkipsDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := AfterRestart(ctx, time.Minute, time.Second, 0, func(context.Context) (*grpcclient.AgentConnection, error) {
		t.Fatal("unexpected dial")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLateLocalWinnerCloses(t *testing.T) {
	lost := make(closed)
	local := &grpcclient.AgentConnection{}
	local.AddCloser(lost)
	tunnel := &grpcclient.AgentConnection{AgentService: versionClient{}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := PreferLocal(ctx, time.Second, 0, true, func(ctx context.Context) *grpcclient.AgentConnection {
		<-ctx.Done()
		return local
	}, func(context.Context) (*grpcclient.AgentConnection, error) { return tunnel, nil }, nil)
	if err != nil || conn != tunnel {
		t.Fatalf("tunnel not selected: %v", err)
	}
	defer conn.Close()
	select {
	case <-lost:
	case <-ctx.Done():
		t.Fatal("late winner leaked")
	}
}
