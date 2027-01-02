package liteclient

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	wendypb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// pingBoard is the board's end of a WendyCom connection: it streams sensor
// data, numbered from 0, and answers each ping command with answer's result
// and data. Its clock started five seconds before it did.
type pingBoard struct {
	link   *directLink
	boot   time.Time
	answer func(rxUs, txUs uint64) (wendypb.WendyComResult, *sensorlinkpb.Ping)
	pinged chan uint32 // request_id of each ping command it had
}

func startPingBoard(t *testing.T, device net.Conn, answer func(rxUs, txUs uint64) (wendypb.WendyComResult, *sensorlinkpb.Ping)) *pingBoard {
	t.Helper()
	b := &pingBoard{link: newDirectLink(device), boot: time.Now().Add(-5 * time.Second), answer: answer, pinged: make(chan uint32, 64)}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for seq := uint32(0); ; seq++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			if b.link.send(&wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_SensorData{
				SensorData: &sensorlinkpb.SensorData{ChannelId: 1, FrameSeq: seq, TsUs: b.clock()}}}) != nil {
				return
			}
		}
	}()
	go func() {
		for {
			msg, err := b.link.recv(0)
			if err != nil {
				return
			}
			cmd := msg.GetCommand()
			if cmd.GetPing() == nil {
				continue
			}
			rx := b.clock()
			b.pinged <- cmd.GetRequestId()
			resp := &wendypb.WendyComResponse{RequestId: cmd.GetRequestId()}
			var reply *sensorlinkpb.Ping
			if resp.Result, reply = b.answer(rx, b.clock()); reply != nil {
				resp.Data = &wendypb.WendyComResponse_Ping{Ping: reply}
			}
			if b.link.send(&wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_Response{Response: resp}}) != nil {
				return
			}
		}
	}()
	return b
}

func (b *pingBoard) clock() uint64 { return uint64(time.Since(b.boot).Microseconds()) }

func answersWithItsClock(rxUs, txUs uint64) (wendypb.WendyComResult, *sensorlinkpb.Ping) {
	return wendypb.WendyComResult_WENDY_COM_RESULT_OK, &sensorlinkpb.Ping{RxUs: &rxUs, TxUs: &txUs}
}

func TestClockPingReturnsTheBoardsReadingsBetweenItsOwn(t *testing.T) {
	c, device := connectedOverPipe(t)
	board := startPingBoard(t, device, answersWithItsClock)
	for range 3 {
		before := time.Now()
		ping, err := c.ClockPing(context.Background(), 2*time.Second)
		after := time.Now()
		if err != nil {
			t.Fatal(err)
		}
		if ping.Sent.Before(before) || ping.Received.Before(ping.Sent) || ping.Received.After(after) {
			t.Fatalf("ping sent at %s and answered at %s, outside the call from %s to %s", ping.Sent, ping.Received, before, after)
		}
		if ping.Reply == nil || ping.Reply.RxUs == nil || ping.Reply.TxUs == nil {
			t.Fatalf("reply = %v, want the board's readings", ping.Reply)
		}
		// The board read its clock while this end waited, give or take the
		// microsecond it reads in.
		rx, tx := time.Duration(ping.Reply.GetRxUs())*time.Microsecond, time.Duration(ping.Reply.GetTxUs())*time.Microsecond
		sent, received := ping.Sent.Sub(board.boot), ping.Received.Sub(board.boot)
		if rx < sent-time.Microsecond || tx < rx || tx > received+time.Microsecond {
			t.Fatalf("the board had the ping from %s to %s; this end sent it at %s and had the answer at %s", rx, tx, sent, received)
		}
	}
}

func TestClockPingFromFirmwareThatAnswersWithoutItsClock(t *testing.T) {
	c, device := connectedOverPipe(t)
	startPingBoard(t, device, func(uint64, uint64) (wendypb.WendyComResult, *sensorlinkpb.Ping) {
		return wendypb.WendyComResult_WENDY_COM_RESULT_OK, nil
	})
	ping, err := c.ClockPing(context.Background(), 2*time.Second)
	if err != nil || ping.Reply != nil {
		t.Fatalf("ClockPing = %+v, %v; want an answer without readings and no error", ping, err)
	}
}

func TestClockPingFromFirmwareThatRefusesADevicePeersPing(t *testing.T) {
	c, device := connectedOverPipe(t)
	startPingBoard(t, device, func(uint64, uint64) (wendypb.WendyComResult, *sensorlinkpb.Ping) {
		return wendypb.WendyComResult_WENDY_COM_RESULT_BAD_STATE, nil
	})
	if _, err := c.ClockPing(context.Background(), 2*time.Second); !errors.Is(err, ErrBadState) {
		t.Fatalf("ClockPing error = %v, want the device's bad state", err)
	}
	// The connection is as it was: the next command is answered too.
	if _, err := c.ClockPing(context.Background(), 2*time.Second); !errors.Is(err, ErrBadState) {
		t.Fatalf("second ClockPing error = %v", err)
	}
}

// Sensor data and ping answers come over one connection and one read loop.
// Pinging as fast as the board answers neither loses nor reorders a frame.
func TestClockPingsLeaveTheSensorStreamInOrder(t *testing.T) {
	c, device := connectedOverPipe(t)
	startPingBoard(t, device, answersWithItsClock)
	seqs := make(chan uint32, 4096)
	remove := c.AddSensorDataListener(func(d *sensorlinkpb.SensorData) { seqs <- d.GetFrameSeq() })
	defer remove()

	ctx, cancel := context.WithCancel(context.Background())
	pinged := make(chan int, 1)
	go func() {
		n := 0
		for ctx.Err() == nil {
			if _, err := c.ClockPing(ctx, 2*time.Second); err == nil {
				n++
			}
		}
		pinged <- n
	}()
	next := <-seqs
	for range 200 {
		select {
		case got := <-seqs:
			if next++; got != next {
				t.Fatalf("frame %d came after frame %d", got, next-1)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the sensor stream stopped while pings were answered")
		}
	}
	cancel()
	if n := <-pinged; n < 10 {
		t.Fatalf("%d pings answered beside 200 frames, want the two interleaved", n)
	}
}

func TestClockPingGivesUpWhenItsContextEnds(t *testing.T) {
	c, device := connectedOverPipe(t)
	go newDirectLink(device).recv(0) //nolint:errcheck // a board that never answers
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.ClockPing(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ClockPing error = %v, want the context's", err)
	}
}
