package meshappstream

import (
	"context"
	"io"
	"net"
	"sync"
	"time"
)

const meshForwardFlows = 8

// SetupTimeout bounds TLS and application port acknowledgement. Routed
// BLE certificate flights can exceed a minute.
const SetupTimeout = 120 * time.Second

// Forward accepts up to eight concurrent streams on the supplied listener.
// The dial context bounds setup only. Each successful dial must return an
// independent connection which stays alive until closed. Cancelling ctx
// closes the listener and joins all active flows.
// A full listener refuses another accepted connection rather than creating a
// goroutine or queue for it. Ctrl+C closes the listener and every owned flow.
func Forward(ctx context.Context, listener net.Listener, dial func(context.Context) (net.Conn, error)) error {
	owner, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(owner, func() { _ = listener.Close() })
	defer stop()
	var flows sync.WaitGroup
	defer flows.Wait()
	admission := make(chan struct{}, meshForwardFlows)
	for {
		local, err := listener.Accept()
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case admission <- struct{}{}:
		default:
			_ = local.Close()
			continue
		}
		flows.Add(1)
		go func() {
			defer flows.Done()
			defer func() { <-admission }()
			defer local.Close()
			setup, stop := context.WithTimeout(owner, SetupTimeout)
			remote, err := dial(setup)
			stop()
			if err != nil {
				return
			}
			defer remote.Close()
			relayMeshForward(owner, local, remote)
		}()
	}
}

func relayMeshForward(ctx context.Context, local, remote net.Conn) {
	stop := context.AfterFunc(ctx, func() { _ = local.Close(); _ = remote.Close() })
	defer stop()
	completed := make(chan error, 2)
	copyDirection := func(destination, source net.Conn) {
		_, err := io.CopyBuffer(destination, source, make([]byte, ChunkSize))
		if err == nil {
			if half, ok := destination.(interface{ CloseWrite() error }); ok {
				err = half.CloseWrite()
			}
		}
		completed <- err
	}
	go copyDirection(remote, local)
	go copyDirection(local, remote)
	for count := 0; count < 2; count++ {
		select {
		case err := <-completed:
			if err != nil {
				_ = local.Close()
				_ = remote.Close()
			}
		case <-ctx.Done():
			_ = local.Close()
			_ = remote.Close()
			// Join both copies after closing their actual owned sockets.
			for ; count < 2; count++ {
				<-completed
			}
			return
		}
	}
}
