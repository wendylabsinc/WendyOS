package sensorlink

import (
	"testing"
	"time"

	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

func TestPingIsAnsweredWithBothReadingsAndAnAnswerNever(t *testing.T) {
	ping := NewPing(1500 * time.Microsecond).GetPing()
	if ping.TsUs != 1500 || ping.RxUs != nil || ping.TxUs != nil {
		t.Fatalf("ping %v", ping)
	}
	answer := PingReply(ping, 9*time.Second, 9*time.Second+120*time.Microsecond).GetPing()
	if answer.GetTsUs() != 1500 || answer.RxUs == nil || answer.GetRxUs() != 9_000_000 || answer.TxUs == nil || answer.GetTxUs() != 9_000_120 {
		t.Fatalf("answer %v", answer)
	}
	if again := PingReply(answer, time.Second, time.Second); again != nil {
		t.Fatalf("an answer was answered: %v", again)
	}
	rx := uint64(0)
	if again := PingReply(&sensorlinkpb.Ping{RxUs: &rx}, time.Second, time.Second); again != nil {
		t.Fatalf("a ping that carries a reading of zero was answered: %v", again)
	}

	start := time.Unix(1_700_000_000, 0)
	b, ok := Bracket(answer, start, 2300*time.Microsecond)
	if !ok || b.Sent.Sub(start) != 1500*time.Microsecond || b.Received.Sub(start) != 2300*time.Microsecond ||
		b.PeerRx != 9*time.Second || b.PeerTx != 9*time.Second+120*time.Microsecond {
		t.Fatalf("bracket %+v (ok %v)", b, ok)
	}
	if _, ok := Bracket(ping, start, time.Second); ok {
		t.Fatal("a ping without readings made a bracket")
	}
	huge := ^uint64(0)
	if _, ok := Bracket(&sensorlinkpb.Ping{RxUs: &huge, TxUs: &huge}, start, time.Second); ok {
		t.Fatal("readings that are no times made a bracket")
	}
}
