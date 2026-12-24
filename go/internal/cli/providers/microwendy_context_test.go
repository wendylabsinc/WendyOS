package providers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"google.golang.org/grpc"
)

func TestStreamConsoleCancelsCloudConnection(t *testing.T) {
	started := make(chan struct{})
	setCloudRelayDialer(t, func(ctx context.Context, _ models.ExternalDevice) (*grpc.ClientConn, context.Context, error) {
		close(started)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	completed := make(chan error, 1)
	go func() {
		completed <- (&MicroWendyProvider{}).StreamConsole(ctx, models.ExternalDevice{
			ConnectionInfo: map[string]string{"type": "Cloud", "assetId": "asset"},
		}, func(liteclient.ConsoleChunk) error { return nil })
	}()
	<-started
	cancel()
	select {
	case err := <-completed:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("connection error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("console connection ignored cancellation")
	}
}
