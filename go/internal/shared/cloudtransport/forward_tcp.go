package cloudtransport

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ServeTCPForward copies each local connection to a fresh stream from dial.
// Cancellation closes ln. A dial failure ends only that connection.
func ServeTCPForward(ctx context.Context, ln net.Listener, dial func(context.Context) (net.Conn, error), dialFailed func(error)) error {
	return serveTCPForward(ctx, ln, dial, dialFailed, nil)
}

// serveTCPForward accepts connections on ln until ctx ends and relays each one
// through its own tunnel connection from dial. It closes ln when ctx ends and
// then returns nil; any other accept failure is returned. A failed dial drops
// that one local connection and is reported to dialFailed. A connection the
// device closes without an answer is reported to unanswered, when one is
// given. `wendy cloud tunnel` and the tunnel `wendy run` opens to a cloud app
// (cloudAppTunnel) both forward through it.
func serveTCPForward(ctx context.Context, ln net.Listener, dial func(context.Context) (net.Conn, error), dialFailed func(error), unanswered *unansweredNotice) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		tcpConn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accepting connection: %w", err)
		}
		go serveForwardedConn(ctx, tcpConn, dial, dialFailed, unanswered)
	}
}

func serveForwardedConn(ctx context.Context, tcpConn net.Conn, dial func(context.Context) (net.Conn, error), dialFailed func(error), unanswered *unansweredNotice) {
	defer tcpConn.Close()
	tunnel, err := dial(ctx)
	if err != nil {
		if dialFailed != nil {
			dialFailed(err)
		}
		return
	}
	if unanswered == nil {
		relayTunnel(ctx, tcpConn, tunnel)
		return
	}
	opened := unanswered.now()
	if relayTunnel(ctx, tcpConn, tunnel) && unanswered.now().Sub(opened) <= unanswered.window {
		unanswered.report()
	}
}

const (
	// unansweredWindow is how soon after its tunnel opens a forwarded
	// connection must end to be reported as unanswered. A device with nothing
	// on the port ends it within moments; a later end is more likely the
	// app's own, such as an idle timeout.
	unansweredWindow = 15 * time.Second
	// unansweredNoticeInterval spaces the notices, so a client that retries
	// or opens several connections at once gets one line, not one each.
	unansweredNoticeInterval = 10 * time.Second
)

// unansweredNotice tells the user about forwarded connections that end the
// way they do when nothing listens on the device's port: the device ends the
// tunnel within window of it opening, without sending a byte, while the local
// client still waits. The device's own reason stays in its log, so the notice
// names a likely cause, at most once per interval.
type unansweredNotice struct {
	window, interval time.Duration
	now              func() time.Time
	notify           func()

	mu       sync.Mutex
	notified time.Time // when notify last ran; zero until it has
}

func newUnansweredNotice(notify func()) *unansweredNotice {
	return &unansweredNotice{window: unansweredWindow, interval: unansweredNoticeInterval, now: time.Now, notify: notify}
}

// report notifies of one unanswered connection, unless a notice went out less
// than interval ago.
func (u *unansweredNotice) report() {
	now := u.now()
	u.mu.Lock()
	due := u.notified.IsZero() || now.Sub(u.notified) >= u.interval
	if due {
		u.notified = now
	}
	u.mu.Unlock()
	if due {
		u.notify()
	}
}

// relayTunnel copies between a forwarded local connection and its tunnel
// until the tunnel's side ends or ctx does. Forward local EOF as a half-close
// when the tunnel supports it, keeping the response path open. The tunnel
// ending does: nothing more can come back, and a tunnel whose device side has
// ended takes nothing more either, so the local connection is closed at once
// rather than left open until its client gives up waiting.
//
// It reports whether the relay ended the way it does when nothing answers on
// the device: the tunnel ended cleanly, without a byte from the device, while
// the local client was still connected.
func relayTunnel(ctx context.Context, tcpConn, tunnelConn io.ReadWriteCloser) (unanswered bool) {
	defer tcpConn.Close()
	defer tunnelConn.Close()
	local := &endNotingReader{Reader: tcpConn}
	clientFailed := make(chan struct{}, 1)
	go func() {
		_, err := io.Copy(tunnelConn, local)
		if half, ok := tunnelConn.(interface{ CloseWrite() error }); ok {
			if err == nil {
				err = half.CloseWrite()
			}
			// Let the return path report tunnel write failures. A device
			// closing its port can also make the uplink write fail.
			if err != nil && local.ended.Load() {
				clientFailed <- struct{}{}
			}
		}
	}()
	type copied struct {
		n   int64
		err error
	}
	fromTunnel := make(chan copied, 1)
	go func() {
		n, err := io.Copy(tcpConn, tunnelConn)
		fromTunnel <- copied{n, err}
	}()
	select {
	case <-ctx.Done():
		return false
	case <-clientFailed:
		return false
	case c := <-fromTunnel:
		// A tunnel that ctx ended also reads as a clean end.
		return c.n == 0 && c.err == nil && !local.ended.Load() && ctx.Err() == nil
	}
}

// endNotingReader notes when its source has ended, by EOF or by an error.
type endNotingReader struct {
	io.Reader
	ended atomic.Bool
}

func (r *endNotingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		r.ended.Store(true)
	}
	return n, err
}
