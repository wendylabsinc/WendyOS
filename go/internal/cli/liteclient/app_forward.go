package liteclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshappstream"
)

const (
	appForwardCategory = 2
	appForwardChunk    = 1024
	appForwardFlows    = 4
)
const (
	appProbe byte = iota
	appOpen
	appReady
	appRead
	appWrite
	appShutdown
	appClose
)
const (
	appOK byte = iota
	appAgain
	appEOF
	appDenied
	appBusy
	appFailed
	appInvalid
)

// AppForwarder shares one authenticated WendyCom link between browser TCP
// connections. Closing the owning client closes all remote sockets. No mesh
// route, extra Cloud grant, or device update is involved.
type AppForwarder struct{ mux *appForwardMux }
type appForwardMux struct {
	client   *WendyLiteClient
	link     *directLink
	gate     chan struct{}
	reply    chan []byte
	mu       sync.Mutex
	used     [appForwardFlows]bool
	released chan struct{}
}

// OpenAppForwarder probes the additive protocol before a listener is exposed.
// Older firmware discards extension frames: the bounded probe then fails and
// closes this dedicated client. The caller must not reuse a failed client.
func (c *WendyLiteClient) OpenAppForwarder(ctx context.Context) (*AppForwarder, error) {
	l, ok := c.link.(*directLink)
	if !ok || l.isSerial || c.PeerCertificate() == nil {
		return nil, errors.New("Lite app forwarding requires an authenticated network connection")
	}
	m := &appForwardMux{client: c, link: l, gate: make(chan struct{}, 1), reply: make(chan []byte, 1), released: make(chan struct{})}
	if !l.appForward.CompareAndSwap(nil, m) {
		return nil, errors.New("Lite app forwarding already opened")
	}
	r, err := m.exchange(ctx, []byte{appProbe, 0, 1})
	if err != nil {
		_ = l.close()
		return nil, fmt.Errorf("Lite app forwarding probe failed (firmware must support Cloud app forwarding): %w", err)
	}
	if len(r) != 4 || r[2] != appOK || r[3] != 1 {
		_ = l.close()
		return nil, errors.New("Lite firmware does not support app forwarding version 1")
	}
	return &AppForwarder{mux: m}, nil
}

// One bounded exchange at a time lets the normal read loop keep servicing
// management and sensors. Cancellation stops the caller immediately, but the
// worker drains its ordered reply before admitting the next request. Only an
// actual transport failure closes the shared connection.
func (m *appForwardMux) exchange(ctx context.Context, b []byte) ([]byte, error) {
	select {
	case m.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.client.Done():
		return nil, net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		<-m.gate
		return nil, err
	}
	type result struct {
		body []byte
		err  error
	}
	finished := make(chan result, 1)
	go func() {
		defer func() { <-m.gate }()
		budget, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(budget, func() { _ = m.link.close() })
		defer stop()
		if err := m.link.sendFrame(appForwardCategory, b); err != nil {
			_ = m.link.close()
			finished <- result{err: err}
			return
		}
		select {
		case r := <-m.reply:
			if len(r) < 3 || r[0] != b[0] || r[1] != b[1] || r[2] > appInvalid {
				_ = m.link.close()
				finished <- result{err: errors.New("invalid Lite app forwarding reply")}
				return
			}
			finished <- result{body: r}
		case <-budget.Done():
			finished <- result{err: budget.Err()}
		case <-m.client.Done():
			finished <- result{err: net.ErrClosed}
		}
	}()
	select {
	case r := <-finished:
		return r.body, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func appStatus(r []byte) error {
	switch r[2] {
	case appOK:
		return nil
	case appEOF:
		return io.EOF
	case appDenied:
		return errors.New("app port is not registered for forwarding; the native app must opt in")
	case appBusy:
		return errors.New("Lite app forwarding is busy (maximum four connections)")
	case appFailed:
		return errors.New("Lite could not connect to or exchange data with the app server")
	default:
		return errors.New("invalid Lite app forwarding operation")
	}
}

func (f *AppForwarder) Dial(ctx context.Context, port uint16) (net.Conn, error) {
	m := f.mux
	id := -1
	for id < 0 {
		m.mu.Lock()
		for i, used := range m.used {
			if !used {
				id = i
				m.used[i] = true
				break
			}
		}
		released := m.released
		m.mu.Unlock()
		if id >= 0 {
			break
		}
		select {
		case <-released:
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for a free Lite app connection (maximum four): %w", ctx.Err())
		case <-m.client.Done():
			return nil, net.ErrClosed
		}
	}
	owner, cancel := context.WithCancel(context.Background())
	c := &appForwardTransport{mux: m, id: byte(id), ctx: owner, cancel: cancel}
	r, err := m.exchange(ctx, []byte{appOpen, byte(id), byte(port >> 8), byte(port)})
	for err == nil && r[2] == appAgain {
		if err = appPause(ctx); err != nil {
			break
		}
		r, err = m.exchange(ctx, []byte{appReady, byte(id)})
	}
	if err == nil {
		err = appStatus(r)
	}
	if err != nil {
		c.close()
		return nil, err
	}
	return meshappstream.New(owner, c.close, c, appForwardChunk), nil
}

func appPause(ctx context.Context) error {
	t := time.NewTimer(10 * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The shared stream adapter handles buffering, deadlines, and half-close.
// This type only translates that transport contract into Lite wire exchanges.
type appForwardTransport struct {
	mux    *appForwardMux
	id     byte
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (s *appForwardTransport) request(op byte, payload []byte) ([]byte, error) {
	request := append([]byte{op, s.id}, payload...)
	for {
		r, err := s.mux.exchange(s.ctx, request)
		if err != nil {
			return nil, err
		}
		if r[2] != appAgain {
			return r, appStatus(r)
		}
		if err := appPause(s.ctx); err != nil {
			return nil, err
		}
	}
}
func (s *appForwardTransport) Recv() ([]byte, bool, error) {
	r, err := s.request(appRead, nil)
	if err != nil {
		return nil, false, err
	}
	if len(r) <= 3 {
		return nil, false, errors.New("empty Lite app read reply")
	}
	return r[3:], false, nil
}
func (s *appForwardTransport) Send(payload []byte, halfClose bool) error {
	for len(payload) > 0 {
		size := min(len(payload), appForwardChunk)
		r, err := s.request(appWrite, payload[:size])
		if err != nil {
			return err
		}
		if len(r) != 5 {
			return errors.New("invalid Lite app write acknowledgement")
		}
		n := int(binary.BigEndian.Uint16(r[3:]))
		if n < 1 || n > size {
			return errors.New("invalid Lite app write count")
		}
		payload = payload[n:]
	}
	if halfClose {
		_, err := s.request(appShutdown, nil)
		return err
	}
	return nil
}

// SHUTDOWN above already carries the half-close. There is no separate per-flow
// WendyCom transport to close: it is shared with the other browser flows.
func (s *appForwardTransport) CloseSend() error { return nil }
func (s *appForwardTransport) close() {
	s.once.Do(func() {
		s.cancel()
		// Cleanup must not block the common adapter's cancellation path. Ordered
		// exchanges drain before CLOSE; only then may the flow ID be reused.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			if _, err := s.mux.exchange(ctx, []byte{appClose, s.id}); err != nil {
				_ = s.mux.link.close()
			}
			s.mux.mu.Lock()
			s.mux.used[s.id] = false
			close(s.mux.released)
			s.mux.released = make(chan struct{})
			s.mux.mu.Unlock()
		}()
	})
}
