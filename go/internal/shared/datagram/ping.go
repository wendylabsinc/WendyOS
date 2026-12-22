package datagram

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// PingSession is the slice of datagramSession that Ping needs.
type PingSession interface {
	SendEcho(req *cloudpb.IcmpEchoRequest) error
	Recv() (*cloudpb.TunnelData, error)
}

type Stats struct {
	Sent, Received int
	Min, Avg, Max  time.Duration
	// Err is the transport error (if any) that ended the recv loop — e.g.
	// PermissionDenied, Unauthenticated, or a mesh-disabled rejection. Nil
	// means the recv loop never errored (a silent device, or the ping ended
	// normally). Callers should only fall back to the generic "may need a
	// WendyOS update" hint when this is nil; otherwise surface it (through
	// OpenError, which still special-cases DeadlineExceeded/
	// Unavailable into the same hint).
	Err error
}

// Ping sends one echo per interval (count of 0 = unbounded), prints
// each matched reply to out, and returns aggregate stats once every echo has
// either been answered or the ctx ends. Replies are matched to a pending
// request by sequence number; only replies carrying this process's identifier
// are considered (so two concurrent `wendy cloud ping` runs against the same
// device don't cross-count each other's replies).
func Ping(ctx context.Context, session PingSession, target string, count int, interval time.Duration, out io.Writer) Stats {
	identifier := uint32(os.Getpid() & 0xFFFF)
	type sentEcho struct{ originate time.Time }
	type receivedEcho struct {
		reply *cloudpb.IcmpEchoReply
		at    time.Time
	}
	var (
		stats     Stats
		pending   = map[uint32]sentEcho{} // keyed by sequence
		total     time.Duration
		done      = make(chan struct{})
		replies   = make(chan receivedEcho, 16)
		lifeErrMu sync.Mutex
		lifeErr   error // first transport error out of the recv loop, guarded by lifeErrMu
	)
	setLifeErr := func(err error) {
		lifeErrMu.Lock()
		if lifeErr == nil {
			lifeErr = err
		}
		lifeErrMu.Unlock()
	}

	go func() {
		defer close(done)
		for {
			msg, err := session.Recv()
			if err != nil {
				setLifeErr(err)
				return
			}
			if r := msg.GetIcmpReply(); r != nil && r.GetIdentifier() == identifier {
				// A synchronous agent RPC can block the send loop while earlier
				// replies wait in this queue. Measure arrival, not queue drain.
				received := receivedEcho{reply: r, at: time.Now()}
				select {
				case replies <- received:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	seq := uint32(0)
	// sendOne returns false once the requested count has been dispatched (or
	// on a transport error), which the caller uses to stop the send phase.
	// stats.Sent and pending are only updated after sendEcho actually
	// succeeds, so a transport failure doesn't get counted as a lost reply.
	sendOne := func() bool {
		if count > 0 && int(seq) >= count {
			return false
		}
		seq++
		now := time.Now()
		req := &cloudpb.IcmpEchoRequest{
			Identifier:      identifier,
			Sequence:        seq,
			Payload:         []byte("wendy-ping"),
			OriginateUnixNs: uint64(now.UnixNano()),
		}
		if err := session.SendEcho(req); err != nil {
			setLifeErr(err)
			return false
		}
		pending[seq] = sentEcho{originate: now}
		stats.Sent++
		return true
	}
	if !sendOne() {
		lifeErrMu.Lock()
		stats.Err = lifeErr
		lifeErrMu.Unlock()
		return stats
	}

	// Grace window after the last send so the final reply(ies) can still
	// arrive; armed exactly once, when the send phase ends (all echoes
	// dispatched, or a transport error stopped it early).
	graceTimer := time.NewTimer(24 * time.Hour)
	defer graceTimer.Stop()
	sendingDone := false
	armGrace := func() {
		if sendingDone {
			return // already armed — a re-fired ticker.C must not push the deadline out again
		}
		sendingDone = true
		ticker.Stop()
		grace := interval
		if grace < 500*time.Millisecond {
			grace = 500 * time.Millisecond
		}
		graceTimer.Reset(grace)
	}

	finish := func() Stats {
		stats.Avg = pingAvg(total, stats.Received)
		lifeErrMu.Lock()
		stats.Err = lifeErr
		lifeErrMu.Unlock()
		return stats
	}

	for {
		select {
		case received := <-replies:
			r := received.reply
			if s, ok := pending[r.GetSequence()]; ok {
				delete(pending, r.GetSequence())
				rtt := received.at.Sub(s.originate)
				stats.Received++
				total += rtt
				if stats.Min == 0 || rtt < stats.Min {
					stats.Min = rtt
				}
				if rtt > stats.Max {
					stats.Max = rtt
				}
				fmt.Fprintf(out, "reply from %s: seq=%d time=%s\n", target, r.GetSequence(), rtt.Round(time.Microsecond))
			}
			if count > 0 && len(pending) == 0 && stats.Sent >= count {
				return finish()
			}
		case <-ticker.C:
			if !sendOne() {
				armGrace()
			}
		case <-graceTimer.C:
			return finish()
		case <-ctx.Done():
			return finish()
		case <-done:
			return finish()
		}
	}
}

func pingAvg(total time.Duration, n int) time.Duration {
	if n == 0 {
		return 0
	}
	return total / time.Duration(n)
}

// agentRPCPingSession measures an actual request/response over the authorized
// wendy-agent tunnel. Cloud's standard catalog has no DATAGRAM/ping service.
type agentRPCPingSession struct {
	ctx     context.Context
	conn    *grpcclient.AgentConnection
	replies chan *cloudpb.TunnelData
}

func (s *agentRPCPingSession) SendEcho(req *cloudpb.IcmpEchoRequest) error {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	if _, err := s.conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err != nil {
		return err
	}
	reply := &cloudpb.TunnelData{IcmpReply: &cloudpb.IcmpEchoReply{Identifier: req.Identifier, Sequence: req.Sequence, Payload: req.Payload, OriginateUnixNs: req.OriginateUnixNs}}
	select {
	case s.replies <- reply:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
func (s *agentRPCPingSession) Recv() (*cloudpb.TunnelData, error) {
	select {
	case reply := <-s.replies:
		return reply, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func Agent(ctx context.Context, conn *grpcclient.AgentConnection) PingSession {
	return &agentRPCPingSession{ctx: ctx, conn: conn, replies: make(chan *cloudpb.TunnelData, 1)}
}
