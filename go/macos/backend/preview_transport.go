package backend

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
)

type previewRequestKey struct{}

// Each attempt, including a retry on a stale keep-alive, gets time to open
// the tunnel. The shorter HTTP budget starts when a socket is ready and
// covers reading the body, even when the connection came from the pool.
func previewRequestContext(parent context.Context) (context.Context, context.CancelFunc) {
	const setupTimeout = 10 * time.Second
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(setupTimeout, func() { cancel(context.DeadlineExceeded) })
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { timer.Reset(setupTimeout) },
		GotConn: func(httptrace.GotConnInfo) { timer.Reset(5 * time.Second) },
	}
	// net/http strips cancellation from DialContext but preserves values.
	request := context.WithValue(ctx, previewRequestKey{}, ctx)
	return httptrace.WithClientTrace(request, trace), func() {
		timer.Stop()
		cancel(nil)
	}
}

// The pool belongs to one preview session and one authorized app port.
// Dial directly so a rejected tunnel reaches the caller as the HTTP error.
func newPreviewTransport(life context.Context, dial func(context.Context) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		MaxConnsPerHost: 1,
		IdleConnTimeout: 90 * time.Second, // Match the default HTTP transport.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			request, ok := ctx.Value(previewRequestKey{}).(context.Context)
			if !ok {
				return nil, errors.New("missing preview request context")
			}
			if err := context.Cause(request); err != nil {
				return nil, err
			}
			if err := life.Err(); err != nil {
				return nil, err
			}

			// A relay may retain its context. Cancel an abandoned open,
			// then let the session own the stream across successful polls.
			setup, cancel := context.WithCancel(life)
			defer cancel()
			stop := context.AfterFunc(request, cancel)
			defer stop()
			conn, err := clouddefaults.DetachedTunnel(setup, dial)
			if err != nil {
				return nil, err
			}
			if err := context.Cause(request); err != nil {
				_ = conn.Close()
				return nil, err
			}
			stopClose := context.AfterFunc(life, func() { _ = conn.Close() })
			return withConnRelease(conn, func() { stopClose() }), nil
		},
	}
}
