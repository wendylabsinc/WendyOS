package liteclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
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
	c := &appForwardConn{mux: m, id: byte(id), port: port, closed: make(chan struct{}), changed: make(chan struct{})}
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
		_ = c.Close()
		return nil, err
	}
	return c, nil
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

type appForwardConn struct {
	mux                         *appForwardMux
	id                          byte
	port                        uint16
	readMu, writeMu             sync.Mutex
	mu                          sync.Mutex
	readDeadline, writeDeadline time.Time
	changed                     chan struct{}
	closed                      chan struct{}
	once                        sync.Once
	writeClosed                 bool
	pending                     []byte // at most one received chunk, owned by readMu
}

// Deadline changes wake the waiter without interrupting an ordered exchange.
// A timed-out flow is closed; other browser flows retain their shared link.
func (c *appForwardConn) operation(read bool, op byte, payload []byte) ([]byte, error) {
	for {
		select {
		case <-c.closed:
			return nil, net.ErrClosed
		default:
		}
		c.mu.Lock()
		initialDeadline := c.writeDeadline
		if read {
			initialDeadline = c.readDeadline
		}
		c.mu.Unlock()
		if !initialDeadline.IsZero() && !time.Now().Before(initialDeadline) {
			go c.Close()
			return nil, os.ErrDeadlineExceeded
		}
		ctx, cancel := context.WithCancel(context.Background())
		type result struct {
			body []byte
			err  error
		}
		finished := make(chan result, 1)
		request := append([]byte{op, c.id}, payload...)
		go func() {
			r, err := c.mux.exchange(ctx, request)
			if err == nil && r[2] == appAgain {
				err = appPause(ctx)
			}
			finished <- result{r, err}
		}()
		var r result
	wait:
		for {
			c.mu.Lock()
			deadline := c.writeDeadline
			if read {
				deadline = c.readDeadline
			}
			changed := c.changed
			c.mu.Unlock()
			var expired <-chan time.Time
			var timer *time.Timer
			if !deadline.IsZero() {
				timer = time.NewTimer(time.Until(deadline))
				expired = timer.C
			}
			select {
			case <-c.closed:
				if timer != nil {
					timer.Stop()
				}
				cancel()
				return nil, net.ErrClosed
			case <-expired:
				cancel()
				go c.Close()
				return nil, os.ErrDeadlineExceeded
			case <-changed:
				if timer != nil {
					timer.Stop()
				}
				continue
			case r = <-finished:
				if timer != nil {
					timer.Stop()
				}
				break wait
			}
		}
		cancel()
		if r.err != nil {
			return nil, r.err
		}
		if r.body[2] == appAgain {
			continue
		}
		if err := appStatus(r.body); err != nil {
			return nil, err
		}
		return r.body, nil
	}
}

func (c *appForwardConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 {
		r, err := c.operation(true, appRead, nil)
		if err != nil {
			return 0, err
		}
		if len(r) <= 3 {
			return 0, errors.New("empty Lite app read reply")
		}
		c.pending = r[3:]
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}
func (c *appForwardConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	if c.writeClosed {
		return 0, net.ErrClosed
	}
	written := 0
	for len(p) > 0 {
		size := min(len(p), appForwardChunk)
		r, err := c.operation(false, appWrite, p[:size])
		if err != nil {
			return written, err
		}
		if len(r) != 5 {
			return written, errors.New("invalid Lite app write acknowledgement")
		}
		n := int(binary.BigEndian.Uint16(r[3:]))
		if n < 1 || n > size {
			return written, errors.New("invalid Lite app write count")
		}
		written += n
		p = p[n:]
	}
	return written, nil
}
func (c *appForwardConn) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeClosed {
		return nil
	}
	c.writeClosed = true
	_, err := c.operation(false, appShutdown, nil)
	return err
}
func (c *appForwardConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		c.readMu.Lock()
		defer c.readMu.Unlock()
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if _, err := c.mux.exchange(ctx, []byte{appClose, c.id}); err != nil {
			_ = c.mux.link.close()
		}
		c.mux.mu.Lock()
		c.mux.used[c.id] = false
		close(c.mux.released)
		c.mux.released = make(chan struct{})
		c.mux.mu.Unlock()
	})
	return nil
}

type appForwardAddr string

func (a appForwardAddr) Network() string       { return "wendycom" }
func (a appForwardAddr) String() string        { return string(a) }
func (c *appForwardConn) LocalAddr() net.Addr  { return appForwardAddr("operator") }
func (c *appForwardConn) RemoteAddr() net.Addr { return appForwardAddr(fmt.Sprintf("app:%d", c.port)) }
func (c *appForwardConn) setDeadline(t time.Time, read, write bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if read {
		c.readDeadline = t
	}
	if write {
		c.writeDeadline = t
	}
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}
func (c *appForwardConn) SetDeadline(t time.Time) error      { return c.setDeadline(t, true, true) }
func (c *appForwardConn) SetReadDeadline(t time.Time) error  { return c.setDeadline(t, true, false) }
func (c *appForwardConn) SetWriteDeadline(t time.Time) error { return c.setDeadline(t, false, true) }
