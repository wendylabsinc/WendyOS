package liteclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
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
			return fmt.Errorf("%w: %w while waiting", ErrSerialPortUnavailable, ErrSelectedBoardChanged)
		}
		if err := open(); err != nil {
			return err
		}
		if !board.MatchesPort(port) {
			c.Close()
			return fmt.Errorf("%w: %w while connecting", ErrSerialPortUnavailable, ErrSelectedBoardChanged)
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
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		lease, err = serialsession.Acquire(wait, port)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("%s: %w", port, serialsession.ErrBusy)
		}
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

// NotifyEnrollment wakes monitors parked on this board. Post-flash enrollment
// borrows the installer's reservation for its physical connection.
func (c *WendyLiteClient) NotifyEnrollment(ctx context.Context) error {
	if l := serialsession.Reserved(ctx); l != nil {
		return l.NotifyBoardChanged()
	}
	if c.foregroundLease == nil {
		return errors.New("USB enrollment has no physical board reservation")
	}
	return c.foregroundLease.NotifyBoardChanged()
}

// The serial client assigns unique wire request IDs across foreground sessions.
// Its read loop never waits for a slow local caller while carrying mesh traffic.
type foreground struct {
	mu         sync.Mutex
	ids        map[uint32]uint32
	events     map[uint32]uint32
	topology   map[uint32]uint32 // subscriptions outlive their opening response
	frames     chan *pb.WendyComMessage
	cancel     context.CancelFunc
	sensors    map[uint32]bool
	transfer   bool
	needsReset bool
	closing    map[uint32]bool
	responses  chan struct{}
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
		if r.Result != pb.WendyComResult_WENDY_COM_RESULT_OK {
			if _, opening := f.topology[r.RequestId]; opening {
				// A rejected watch leaves no subscription to cancel.
				delete(f.topology, r.RequestId)
			} else if f.closing[r.RequestId] {
				f.needsReset = true
			}
		}
		delete(f.closing, r.RequestId)
		delete(f.ids, r.RequestId)
		select {
		case f.responses <- struct{}{}:
		default:
		}
		r.RequestId = id
	case m.GetEvent().GetMeshTopology() != nil:
		event := m.GetEvent().GetMeshTopology()
		id, ok := f.topology[event.RequestId]
		if !ok {
			return false
		}
		if event.Frame == nil {
			delete(f.topology, event.RequestId)
		}
		event.RequestId = id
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
	if cmd.GetMeshTopology().GetWatch() {
		if len(f.topology) != 0 {
			return errors.New("USB topology watch already active")
		}
		f.topology = map[uint32]uint32{id: cmd.RequestId}
		// If the caller exits first, drain the opening response and cancel
		// an accepted watch without resetting the shared mesh carrier.
		f.closing[id] = true
	}
	if req := cmd.GetMeshTopologyCancel(); req != nil {
		wire, ok := findWatch(f.topology, req.RequestId)
		if !ok {
			return errors.New("unknown USB topology watch")
		}
		delete(f.topology, wire)
		req.RequestId = wire
		f.closing[id] = true
	}
	f.ids[id] = cmd.RequestId
	cmd.RequestId = id
	if a := cmd.GetConsoleAttach(); a != nil {
		f.closing[id] = true // A rolling log subscription may be renewing as its CLI exits.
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

func findWatch(watches map[uint32]uint32, target uint32) (uint32, bool) {
	for wire, local := range watches {
		if local == target {
			return wire, true
		}
	}
	return 0, false
}

// A CLI interrupted during logs may have sent a final detach without waiting
// for its reply, or exited with a console subscription still on the device.
func (f *foreground) finishConsole(parent context.Context, c *WendyLiteClient) bool {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	for {
		f.mu.Lock()
		if f.needsReset || f.transfer || len(f.sensors) != 0 || len(f.ids) != len(f.closing) {
			f.mu.Unlock()
			return false
		}
		if len(f.ids) == 0 {
			events := slices.Collect(maps.Keys(f.events))
			watches := slices.Collect(maps.Keys(f.topology))
			f.mu.Unlock()
			for _, id := range watches {
				if err := c.cancelTopology(ctx, id); err != nil {
					return false
				}
			}
			for _, id := range events {
				if err := c.sendConsoleDetach(ctx, id, false); err != nil {
					return false
				}
			}
			return true
		}
		f.mu.Unlock()
		select {
		case <-f.responses:
		case <-ctx.Done():
			return false
		case <-c.Done():
			return false
		}
	}
}

// ServeUSBManagement forwards one foreground invocation on category zero.
// Unfinished firmware-owned state is cleared by closing the physical session.
func (c *WendyLiteClient) ServeUSBManagement(parent context.Context, conn net.Conn, reset func()) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	f := &foreground{responses: make(chan struct{}, 1), ids: map[uint32]uint32{}, closing: map[uint32]bool{}, events: map[uint32]uint32{}, sensors: map[uint32]bool{}, frames: make(chan *pb.WendyComMessage, 16), cancel: cancel}
	if !c.foreground.CompareAndSwap(nil, f) {
		return
	}
	defer func() {
		defer c.foreground.CompareAndSwap(f, nil)
		if !f.finishConsole(parent, c) {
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
