package sensorlink

import (
	"context"
	"math"
	"time"

	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// How often one end pings the other to relate the two clocks: a few close
// together when the connection is new, then one every couple of seconds.
const (
	pingBurst    = 8
	pingBurstGap = 100 * time.Millisecond
	pingEvery    = 2 * time.Second
)

// ClockBracket is one answered ping. This end sent it at Sent and had the
// answer at Received, on its own clock; the peer had it from PeerRx to PeerTx
// on the clock it stamps its SensorData with. The peer's clock therefore read
// PeerRx somewhere between Sent and Received, which relates the two clocks to
// within half the time the exchange spent on the way.
type ClockBracket struct {
	Sent, Received time.Time
	PeerRx, PeerTx time.Duration
}

// RunPings calls ping at the pace above until ctx is done or ping fails.
func RunPings(ctx context.Context, ping func() error) {
	wait := time.NewTimer(0)
	defer wait.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
		}
		if ping() != nil {
			return
		}
		if n < pingBurst {
			wait.Reset(pingBurstGap)
		} else {
			wait.Reset(pingEvery)
		}
	}
}

const mostUs = math.MaxInt64 / uint64(time.Microsecond)

func micros(d time.Duration) uint64 { return uint64(max(d, 0) / time.Microsecond) }

// NewPing is a ping sent when this end's clock reads since, counted from an
// instant of its choosing. The reply brings that reading back.
func NewPing(since time.Duration) *sensorlinkpb.Envelope {
	return &sensorlinkpb.Envelope{Msg: &sensorlinkpb.Envelope_Ping{Ping: &sensorlinkpb.Ping{TsUs: micros(since)}}}
}

// PingReply is the answer to a ping that arrived when this end's clock read
// rx, sent when it reads tx: the ping itself with both readings added. It is
// nil for a ping that already carries a reading, which is itself an answer
// and is never answered.
func PingReply(p *sensorlinkpb.Ping, rx, tx time.Duration) *sensorlinkpb.Envelope {
	if p == nil || p.RxUs != nil {
		return nil
	}
	rxUs, txUs := micros(rx), micros(tx)
	return &sensorlinkpb.Envelope{Msg: &sensorlinkpb.Envelope_Ping{Ping: &sensorlinkpb.Ping{TsUs: p.TsUs, RxUs: &rxUs, TxUs: &txUs}}}
}

// Bracket is what the answer p to a ping made with NewPing says. start is the
// instant NewPing's reading was counted from and received this end's reading
// when the answer arrived. ok is false for a ping that is not an answer.
func Bracket(p *sensorlinkpb.Ping, start time.Time, received time.Duration) (b ClockBracket, ok bool) {
	if p == nil || p.RxUs == nil || p.TxUs == nil || p.TsUs > mostUs || *p.RxUs > mostUs || *p.TxUs > mostUs {
		return ClockBracket{}, false
	}
	return ClockBracket{
		Sent: start.Add(time.Duration(p.TsUs) * time.Microsecond), Received: start.Add(received),
		PeerRx: time.Duration(*p.RxUs) * time.Microsecond, PeerTx: time.Duration(*p.TxUs) * time.Microsecond,
	}, true
}
