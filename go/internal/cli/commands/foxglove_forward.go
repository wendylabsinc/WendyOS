package commands

import (
	"context"

	"fmt"
	"io"
	"net"

	"sync"

	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// openFoxgloveConnection reaches the bridge's loopback listener through the
// already selected agent connection. Non-TTY exec preserves WebSocket bytes
// and keeps socat's diagnostics separate from the connection's data.
func openFoxgloveConnection(ctx context.Context, client agentpb.WendyContainerServiceClient) (net.Conn, error) {
	return containerops.OpenExec(ctx, client, foxgloveAppID, []string{"socat", "STDIO", "TCP:127.0.0.1:8765"}, "Foxglove relay")
}

// serveFoxgloveForward owns listener until it returns. Each local connection
// has one exec stream; closing either side tears down both copy directions.
func serveFoxgloveForward(ctx context.Context, listener net.Listener, client agentpb.WendyContainerServiceClient) error {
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
			if err := forwardFoxgloveConnection(ctx, local, client); err != nil && ctx.Err() == nil {
				cliLogln("Foxglove connection failed: %v", err)
			}
		}()
	}
}

func forwardFoxgloveConnection(ctx context.Context, local net.Conn, client agentpb.WendyContainerServiceClient) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer local.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stopClose()
	remote, err := openFoxgloveConnection(ctx, client)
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
