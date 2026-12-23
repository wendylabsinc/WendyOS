package cloudrelay

import (
	"context"
	"io"
	"sync/atomic"
)

// ForwardTCP owns both ends of a forward. A clean directional EOF leaves the
// opposite direction running until it finishes or the tunnel terminates.
func ForwardTCP(ctx context.Context, local, tunnel io.ReadWriteCloser, forwarded func()) (unanswered bool) {
	defer local.Close()
	defer tunnel.Close()

	localRead := &forwardReader{Reader: local}
	var toLocal io.Writer = local
	if forwarded != nil {
		toLocal = forwardWriter{local, forwarded}
		if observed, ok := tunnel.(interface{ ObservePayloadSent(func()) }); ok {
			observed.ObservePayloadSent(forwarded)
		}
	}
	var terminated <-chan struct{}
	if conn, ok := tunnel.(interface{ Done() <-chan struct{} }); ok {
		terminated = conn.Done()
	}
	cleanEnd, _ := tunnel.(interface{ cleanReadEnd() bool })

	up := make(chan error, 1)
	go func() {
		_, err := io.Copy(tunnel, localRead)
		if half, ok := tunnel.(interface{ CloseWrite() error }); ok && err == nil {
			err = half.CloseWrite()
		}
		up <- err
	}()

	type copied struct {
		n           int64
		err         error
		deviceFirst bool
	}
	down := make(chan copied, 1)
	go func() {
		n, err := io.Copy(toLocal, tunnel)
		down <- copied{n, err, !localRead.ended.Load()}
	}()

	deviceFirst := false
	for up != nil || down != nil {
		select {
		case <-ctx.Done():
			return false
		case <-terminated:
			if down == nil || cleanEnd == nil || !cleanEnd.cleanReadEnd() {
				return false
			}
			// A clean terminal read can follow data still being copied locally.
			terminated = nil
		case err := <-up:
			up = nil
			if err != nil {
				return false
			}
		case result := <-down:
			down = nil
			if result.err != nil {
				return false
			}
			half, canCloseWrite := local.(interface{ CloseWrite() error })
			_, directional := tunnel.(interface{ CloseWrite() error })
			if mode, ok := tunnel.(interface{ DirectionalReadEOF() bool }); ok {
				directional = mode.DirectionalReadEOF()
			}
			if cleanEnd != nil && cleanEnd.cleanReadEnd() {
				directional = false
			}
			if !canCloseWrite || !directional {
				return result.n == 0 && !localRead.ended.Load() && ctx.Err() == nil
			}
			if err := half.CloseWrite(); err != nil {
				return false
			}
			deviceFirst = result.deviceFirst
		}
	}
	_ = local.Close()
	if conn, ok := tunnel.(interface{ waitForForwardEnd(context.Context, bool) }); ok {
		conn.waitForForwardEnd(ctx, deviceFirst)
	}
	return false
}

type forwardReader struct {
	io.Reader
	ended atomic.Bool
}

func (r *forwardReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		r.ended.Store(true)
	}
	return n, err
}

type forwardWriter struct {
	io.Writer
	forwarded func()
}

func (w forwardWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.forwarded()
	}
	return n, err
}
