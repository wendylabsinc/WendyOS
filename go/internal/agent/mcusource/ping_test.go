package mcusource

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
)

type plainDialer struct{}

func (plainDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// pingPeer is a raw-TCP source with one generic channel. Its clock started
// five seconds before it did. It sends the agent a ping of its own, and one
// that already carries a reading, which nobody may answer.
type pingPeer struct {
	answers bool // answers pings, as firmware that knows the contract does
	boot    time.Time

	mu        sync.Mutex
	pings     int      // pings the agent sent
	answered  []uint64 // ts_us of the answers the agent sent
	malformed bool     // an answer of the agent's that lacks a reading
}

func (p *pingPeer) clock() uint64 { return uint64(time.Since(p.boot).Microseconds()) }

func (p *pingPeer) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go p.handle(conn)
	}
}

func (p *pingPeer) handle(conn net.Conn) {
	defer conn.Close()
	var writing sync.Mutex
	send := func(env *sensorpb.Envelope) error {
		writing.Lock()
		defer writing.Unlock()
		return sensorlink.WriteMessage(conn, env)
	}
	ping := func(ping *sensorpb.Ping) error {
		return send(&sensorpb.Envelope{Msg: &sensorpb.Envelope_Ping{Ping: ping}})
	}
	if send(&sensorpb.Envelope{Msg: &sensorpb.Envelope_Manifest{Manifest: &sensorpb.SensorManifest{Sensors: genericDescriptors(1)}}}) != nil {
		return
	}
	env, err := sensorlink.ReadMessage(conn)
	if err != nil || len(env.GetSubscribe().GetChannelId()) == 0 {
		return
	}
	go func() {
		for {
			env, err := sensorlink.ReadMessage(conn)
			if err != nil {
				return
			}
			got := env.GetPing()
			if got == nil {
				continue
			}
			rx := p.clock()
			p.mu.Lock()
			if got.RxUs != nil {
				p.answered = append(p.answered, got.TsUs)
				p.malformed = p.malformed || got.TxUs == nil || got.GetTxUs() < got.GetRxUs()
			} else {
				p.pings++
			}
			p.mu.Unlock()
			if got.RxUs == nil && p.answers {
				tx := p.clock()
				_ = ping(&sensorpb.Ping{TsUs: got.TsUs, RxUs: &rx, TxUs: &tx})
			}
		}
	}()
	reading := uint64(1)
	_ = ping(&sensorpb.Ping{TsUs: 777, RxUs: &reading})
	_ = ping(&sensorpb.Ping{TsUs: 888})
	deadline := time.Now().Add(3 * time.Second)
	for seq := uint32(0); ; seq++ {
		p.mu.Lock()
		done := p.pings >= 2 && len(p.answered) > 0
		p.mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		data := &sensorpb.SensorData{ChannelId: 1, FrameSeq: seq, TsUs: p.clock(), Flags: sensorlink.FlagKeyframe | sensorlink.FlagLastChunk, Payload: []byte{1}}
		if send(&sensorpb.Envelope{Msg: &sensorpb.Envelope_Data{Data: data}}) != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Time for an answer that should not come.
	time.Sleep(50 * time.Millisecond)
}

// stream runs one pairing of a supervisor against the peer over raw TCP and
// returns the sink the peer's channel was mounted in.
func (p *pingPeer) stream(t *testing.T) *clockedSink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p.boot = time.Now().Add(-5 * time.Second)
	go p.serve(ln)
	sink := &clockedSink{pickySink: pickySink{accept: map[uint32]bool{1: true}}}
	s := NewSupervisor(zap.NewNop(), nil, func(_ SensorPairing, addr string) (SensorTransport, error) {
		return NewTCPTransport(plainDialer{}, addr), nil
	}, nil, nil)
	s.SetGenericSink(sink)
	if _, err := s.streamOnce(context.Background(), SensorPairing{SourceAssetID: 1, Transport: "tcp"}, ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if len(sink.frames) == 0 {
		t.Fatal("no frames from the peer")
	}
	return sink
}

func TestPingsOnTheConnectionBracketThePeersClock(t *testing.T) {
	peer := &pingPeer{answers: true}
	sink := peer.stream(t)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.brackets) == 0 {
		t.Fatal("no brackets from a peer that answers pings")
	}
	for _, b := range sink.brackets {
		// The peer read its clock between the moments this end sent the
		// ping and had the answer, give or take the microsecond it reads in.
		sent, received := b.Sent.Sub(peer.boot), b.Received.Sub(peer.boot)
		if b.PeerRx < sent-time.Microsecond || b.PeerTx < b.PeerRx || b.PeerTx > received+time.Microsecond {
			t.Fatalf("peer had the ping from %s to %s, this end sent it at %s and had the answer at %s", b.PeerRx, b.PeerTx, sent, received)
		}
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	// Its own ping came back once with both readings; the one that carried a
	// reading already, and the peer's answers to the agent's pings, did not.
	if len(peer.answered) != 1 || peer.answered[0] != 888 || peer.malformed {
		t.Fatalf("the agent answered pings %v (malformed: %v), want only the one sent as 888", peer.answered, peer.malformed)
	}
}

func TestPeerThatAnswersNoPingGivesNoBrackets(t *testing.T) {
	peer := &pingPeer{}
	sink := peer.stream(t)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if peer.pings < 2 || len(sink.brackets) != 0 {
		t.Fatalf("%d pings sent, %d brackets from a peer that answers none", peer.pings, len(sink.brackets))
	}
}
