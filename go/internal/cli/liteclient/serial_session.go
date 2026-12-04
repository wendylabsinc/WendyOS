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

	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

type localManagementLink struct{ *directLink }

func (l *localManagementLink) preferredChunkSize() int { return chunkSizeForSerial }

func (c *WendyLiteClient) connectPhysicalSession(ctx context.Context, port string, probe bool, open func() error) error {
	openSelected := func(board serialsession.Board) error {
		if !board.MatchesPort(port) {
			return fmt.Errorf("%w: selected USB board changed while waiting", ErrSerialPortUnavailable)
		}
		if err := open(); err != nil {
			return err
		}
		if !board.MatchesPort(port) {
			c.Close()
			return fmt.Errorf("%w: selected USB board changed while connecting", ErrSerialPortUnavailable)
		}
		return nil
	}
	if reserved := serialsession.Reserved(ctx); reserved != nil {
		return openSelected(reserved.Board)
	}
	var lease *serialsession.Lease
	var err error
	if probe {
		lease, err = serialsession.TryAcquire(port)
	} else {
		lease, err = serialsession.Acquire(ctx, port)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSerialPortUnavailable, err)
	}
	defer func() {
		if c.foregroundLease == nil {
			lease.Close()
		}
	}()
	conn, err := lease.Dial(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSerialPortUnavailable, err)
	}
	if conn == nil {
		if err := openSelected(lease.Board); err != nil {
			return err
		}
	} else {
		if err = serialsession.Request(ctx, conn, serialsession.Manage); err != nil {
			conn.Close()
			return err
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		var v [8]byte
		_, err = io.ReadFull(conn, v[:])
		stop()
		if err != nil {
			conn.Close()
			return err
		}
		c.peerProtocolVersion = protocolVersion{Major: binary.BigEndian.Uint32(v[:4]), Minor: binary.BigEndian.Uint32(v[4:])}
		c.link = &localManagementLink{newDirectLink(conn)}
		c.startReadLoop()
	}
	c.foregroundLease = lease
	return nil
}

// The serial client assigns unique wire request IDs across foreground sessions.
// Its read loop never waits for a slow local caller while carrying mesh traffic.
type foreground struct {
	mu         sync.Mutex
	ids        map[uint32]uint32
	events     map[uint32]uint32
	frames     chan *pb.WendyComMessage
	cancel     context.CancelFunc
	sensors    map[uint32]bool
	transfer   bool
	needsReset bool
	closing    map[uint32]bool
}

func (f *foreground) deliver(m *pb.WendyComMessage) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case m.GetResponse() != nil:
		r := m.GetResponse()
		id, ok := f.ids[r.RequestId]
		if !ok {
			return false
		}
		if f.closing[r.RequestId] && r.Result != pb.WendyComResult_WENDY_COM_RESULT_OK {
			f.needsReset = true
		}
		delete(f.closing, r.RequestId)
		delete(f.ids, r.RequestId)
		r.RequestId = id
	case m.GetEvent() != nil:
		e := m.GetEvent()
		id, ok := f.events[e.EventId]
		if !ok {
			return false
		}
		e.EventId = id
	case m.GetSensorData() != nil:
		if !f.sensors[m.GetSensorData().GetChannelId()] {
			return false
		}
	default:
		return false
	}
	select {
	case f.frames <- m:
	default:
		f.cancel()
	}
	return true
}

func (f *foreground) prepare(c *WendyLiteClient, m *pb.WendyComMessage) error {
	cmd := m.GetCommand()
	if cmd == nil {
		if m.GetEvent() != nil {
			return nil
		}
		return errors.New("invalid local WendyCom request")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ids) >= 128 {
		return errors.New("too many outstanding WendyCom requests")
	}
	id := c.requestIdGen.Add(1)
	f.ids[id] = cmd.RequestId
	cmd.RequestId = id
	if a := cmd.GetConsoleAttach(); a != nil {
		var wire uint32
		for k, v := range f.events {
			if v == a.EventId {
				wire = k
				break
			}
		}
		if wire == 0 {
			wire = c.eventIdGen.Add(1)
			f.events[wire] = a.EventId
		}
		a.EventId = wire
	}
	if d := cmd.GetConsoleDetach(); d != nil {
		f.closing[id] = true
		for k, v := range f.events {
			if v == d.EventId {
				d.EventId = k
				delete(f.events, k)
				break
			}
		}
	}
	if sub := cmd.GetSensorLinkSubscribe(); sub != nil {
		for _, id := range sub.GetChannelId() {
			f.sensors[id] = true
		}
	}
	if sub := cmd.GetSensorLinkUnsubscribe(); sub != nil {
		f.closing[id] = true
		for _, id := range sub.GetChannelId() {
			delete(f.sensors, id)
		}
	}
	if cmd.GetEnrollmentReset() != nil {
		f.needsReset = true
	} // re-probe after a change of identity
	switch {
	case cmd.GetAppPushBegin() != nil, cmd.GetConfPushBegin() != nil, cmd.GetHostedCompanionOtaBegin() != nil:
		f.transfer = true
	case cmd.GetAppPushEnd() != nil, cmd.GetConfPushEnd() != nil, cmd.GetHostedCompanionOtaEnd() != nil:
		f.closing[id] = true
		f.transfer = false
	}
	return nil
}

// ServeUSBManagement forwards one foreground invocation on category zero.
// Unfinished firmware-owned state is cleared by closing the physical session.
func (c *WendyLiteClient) ServeUSBManagement(parent context.Context, conn net.Conn, reset func()) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	f := &foreground{ids: map[uint32]uint32{}, closing: map[uint32]bool{}, events: map[uint32]uint32{}, sensors: map[uint32]bool{}, frames: make(chan *pb.WendyComMessage, 16), cancel: cancel}
	if !c.foreground.CompareAndSwap(nil, f) {
		return
	}
	defer func() {
		c.foreground.CompareAndSwap(f, nil)
		f.mu.Lock()
		dirty := len(f.ids) != 0 || len(f.events) != 0 || len(f.sensors) != 0 || f.transfer || f.needsReset
		f.mu.Unlock()
		if dirty {
			reset()
		}
	}()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var ready [9]byte
	ready[0] = serialsession.Manage
	binary.BigEndian.PutUint32(ready[1:5], c.peerProtocolVersion.Major)
	binary.BigEndian.PutUint32(ready[5:], c.peerProtocolVersion.Minor)
	if _, err := conn.Write(ready[:]); err != nil {
		return
	}
	link := newDirectLink(conn)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.Done():
				cancel()
				return
			case m := <-f.frames:
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := link.send(m); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); conn.Close(); <-done }()
	for {
		m, err := link.recv(0)
		if err != nil {
			return
		}
		if err = f.prepare(c, m); err != nil {
			return
		}
		if err = c.link.send(m); err != nil {
			return
		}
	}
}
