package mcp

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"

	"google.golang.org/grpc/metadata"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// startMCPProxy starts a local TCP listener that proxies each incoming connection
// to the named container's MCP server via StreamMCP. Returns the listener address
// (e.g. "127.0.0.1:52341") and a close function.
func startMCPProxy(ctx context.Context, conn *grpcclient.AgentConnection, appName string, onError ...func(error)) (addr string, closeFn func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("starting MCP proxy for %q: %w", appName, err)
	}

	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var connections sync.WaitGroup

	go func() {
		defer func() { close(done) }()
		for {
			tcpConn, err := ln.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				if err := serveMCPProxyConn(pctx, conn, appName, tcpConn); err != nil && err != io.EOF {
					for _, report := range onError {
						report(err)
					}
				}
			}()
		}
	}()

	return ln.Addr().String(), func() {
		cancel()
		ln.Close()
		<-done
		connections.Wait()
	}, nil
}

func serveMCPProxyConn(ctx context.Context, conn *grpcclient.AgentConnection, appName string, tcpConn net.Conn) error {
	defer tcpConn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	md := metadata.Pairs("app-name", appName)
	ctx = metadata.NewOutgoingContext(ctx, md)

	stream, err := conn.ContainerService.StreamMCP(ctx)
	if err != nil {
		return err
	}

	errc := make(chan error, 2)
	var pumps sync.WaitGroup
	pumps.Add(2)

	// TCP → gRPC
	go func() {
		defer pumps.Done()
		buf := make([]byte, 32*1024)
		for {
			n, readErr := tcpConn.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&agentpb.MCPChunk{Data: buf[:n]}); sendErr != nil {
					// Send's EOF means the server closed the RPC. The existing
					// receive pump supplies its status; canceling it here can
					// replace Unimplemented with a local HTTP EOF.
					if sendErr != io.EOF {
						errc <- sendErr
					}
					return
				}
			}
			if readErr != nil {
				errc <- readErr
				return
			}
		}
	}()

	// gRPC → TCP
	go func() {
		defer pumps.Done()
		for {
			chunk, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			if _, err := tcpConn.Write(chunk.Data); err != nil {
				errc <- err
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-errc:
	}
	cancel()
	_ = tcpConn.Close()
	pumps.Wait()
	return err
}
