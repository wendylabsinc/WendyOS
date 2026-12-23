package foxglove

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// openConnection reaches the bridge's loopback listener through the
// already selected agent connection. Non-TTY exec preserves WebSocket bytes
// and keeps socat's diagnostics separate from the connection's data.
func openConnection(ctx context.Context, client agentpb.WendyContainerServiceClient) (net.Conn, error) {
	return containerops.OpenExec(ctx, client, AppID, []string{"socat", "STDIO", fmt.Sprintf("TCP:%s:%d", bridgeAddress, BridgePort)}, "Foxglove relay")
}

// serveForward owns listener until it returns. Each local connection
// has one exec stream; closing either side tears down both copy directions.
func serveForward(ctx context.Context, listener net.Listener, client agentpb.WendyContainerServiceClient, failed func(error)) error {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	stopClose := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		cancel()
		_ = listener.Close()
		stopClose()
		active.Wait()
	}()
	for {
		local, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accepting Foxglove connection: %w", err)
		}
		active.Add(1)
		go func() {
			defer active.Done()
			if err := forwardConnection(ctx, local, client); err != nil && ctx.Err() == nil && failed != nil {
				failed(err)
			}
		}()
	}
}

func forwardConnection(ctx context.Context, local net.Conn, client agentpb.WendyContainerServiceClient) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer local.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stopClose()
	remote, err := openConnection(ctx, client)
	if err != nil {
		return err
	}
	defer remote.Close()
	done := make(chan error, 2)
	go func() { _, err := io.Copy(remote, local); done <- err }()
	go func() { _, err := io.Copy(local, remote); done <- err }()
	err = <-done
	cancel()
	_ = local.Close()
	_ = remote.Close()
	<-done
	return err
}

// Confirm the WebSocket handshake through the same path Studio will use. A
// detached deployment can finish before the bridge starts listening.
func waitForBridge(ctx context.Context, client agentpb.WendyContainerServiceClient) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lastErr error
	for {
		probeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return openConnection(probeCtx, client)
		}}
		ws, _, err := websocket.Dial(probeCtx, fmt.Sprintf("ws://%s:%d", bridgeAddress, BridgePort), &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: transport},
			// Current Rust-SDK bridges select foxglove.sdk.v1, while older
			// foxglove_bridge releases select foxglove.websocket.v1.
			Subprotocols: []string{"foxglove.sdk.v1", "foxglove.websocket.v1"},
		})
		if err == nil {
			_ = ws.CloseNow()
		}
		transport.CloseIdleConnections()
		stop()
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for foxglove_bridge WebSocket: %w", lastErr)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
