package mcusource

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// Dialer opens a transport connection to a sensor source. The production
// implementation returns an mTLS net.Conn (see mtlsDialer); tests use plain TCP.
type Dialer interface {
	Dial(ctx context.Context, addr string) (net.Conn, error)
}

// Stream is an active sensorlink session. Frames is closed when the session ends.
type Stream struct {
	Manifest  *sensorlinkpb.SensorManifest
	Frames    <-chan *sensorlink.SensorFrame
	conn      net.Conn
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func (s *Stream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.closeErr = s.conn.Close()
	})
	return s.closeErr
}

// Connect dials the source, reads its manifest, subscribes to channels, and
// streams frames until Close or a read error.
func Connect(ctx context.Context, d Dialer, addr string, channels []uint32) (*Stream, error) {
	frames := make(channelFrameSink, sensorFIFOFrames)
	s, err := connectFrames(ctx, d, addr, channels, frames, nil)
	if err != nil {
		return nil, err
	}
	s.Frames = frames
	return s, nil
}

// connectFrames is Connect with the frames going to a sink. With bracketed
// set it also pings the source on the connection and hands on every ping the
// source answered. Either way it answers the source's own pings, as the
// SensorLink contract asks of both ends.
func connectFrames(ctx context.Context, d Dialer, addr string, channels []uint32, frames frameSink, bracketed func(sensorlink.ClockBracket)) (*Stream, error) {
	conn, err := d.Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("mcusource: dial %s: %w", addr, err)
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &Stream{conn: conn, cancel: cancel}
	// Cancellation must also interrupt the manifest/subscription handshake.
	context.AfterFunc(sctx, func() { _ = s.Close() })
	env, err := sensorlink.ReadMessage(conn)
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("mcusource: read manifest: %w", err)
	}
	manifest := env.GetManifest()
	if manifest == nil {
		s.Close()
		return nil, fmt.Errorf("mcusource: first message was not a manifest")
	}
	if err := sensorlink.WriteMessage(conn, &sensorlinkpb.Envelope{Msg: &sensorlinkpb.Envelope_Subscribe{Subscribe: &sensorlinkpb.Subscribe{ChannelId: channels}}}); err != nil {
		s.Close()
		return nil, fmt.Errorf("mcusource: subscribe: %w", err)
	}
	s.Manifest = manifest
	// The clock both this end's pings and its answers to the source's are
	// read from. Pings and answers come from two goroutines.
	start := time.Now()
	var writing sync.Mutex
	send := func(env *sensorlinkpb.Envelope) error {
		writing.Lock()
		defer writing.Unlock()
		return sensorlink.WriteMessage(conn, env)
	}
	if bracketed != nil {
		go sensorlink.RunPings(sctx, func() error { return send(sensorlink.NewPing(time.Since(start))) })
	}
	go func() {
		defer frames.finish()
		defer s.Close()
		var asm sensorlink.Assembler
		for {
			env, err := sensorlink.ReadMessage(conn)
			if err != nil {
				return
			}
			if p := env.GetPing(); p != nil {
				at := time.Since(start)
				if b, ok := sensorlink.Bracket(p, start, at); ok && bracketed != nil {
					bracketed(b)
				} else if reply := sensorlink.PingReply(p, at, time.Since(start)); reply != nil && send(reply) != nil {
					return
				}
				continue
			}
			d := env.GetData()
			if d == nil {
				continue
			}
			if f := asm.Add(d); f != nil {
				frames.offer(f)
			}
		}
	}()
	return s, nil
}
