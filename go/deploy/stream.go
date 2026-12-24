package deploy

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"io"
)

// StartStream is the receive side of a StartContainer or AttachContainer RPC.
type StartStream interface {
	Recv() (*agentpb.RunContainerLayersResponse, error)
}

// AwaitStarted requires an explicit acknowledgement. The caller controls the
// RPC context and remains responsible for draining or closing the stream.
func AwaitStarted(stream StartStream) error { return containerops.AwaitStarted(stream) }

type Subscription struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Subscription) Done() <-chan struct{} { return s.done }

// Close cancels the subscription and waits for callbacks to return.
// It must not be called from either callback.
func (s *Subscription) Close() { s.cancel(); <-s.done }

// Follow subscribes to live application logs, with no requested history.
// Setup errors are returned directly. Only receive failures call onError.
func Follow(ctx context.Context, client agentpb.WendyTelemetryServiceClient, appName string, receive func(*agentpb.StreamLogsResponse), onError func(error)) (*Subscription, error) {
	if client == nil || appName == "" || receive == nil {
		return nil, errors.New("log client, application name and callback required")
	}
	streamCtx, cancel := context.WithCancel(ctx)
	lastN := int32(0)
	stream, err := client.StreamLogs(streamCtx, &agentpb.StreamLogsRequest{
		AppName: &appName,
		LastN:   &lastN,
	})
	if err != nil {
		cancel()

		return nil, err
	}

	sub := &Subscription{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(sub.done)
		defer cancel()
		for {
			resp, recvErr := stream.Recv()
			if recvErr != nil {
				if !errors.Is(recvErr, io.EOF) && streamCtx.Err() == nil && onError != nil {
					onError(recvErr)
				}
				return
			}
			receive(resp)
		}
	}()
	return sub, nil
}
