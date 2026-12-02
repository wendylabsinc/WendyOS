package mcusource

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// SensorTransport abstracts how a source's manifest and frames are obtained,
// so the supervisor is transport-agnostic (raw-TCP for MCUs, gRPC for agents).
// Stream yields whole frames: a transport reassembles the SensorData chunks
// it receives before queueing them.
type SensorTransport interface {
	// Close releases transport resources, even if no stream was opened.
	Close() error
	FetchManifest(ctx context.Context) (*sensorlinkpb.SensorManifest, error)
	Stream(ctx context.Context, channels []uint32) (<-chan *sensorlink.SensorFrame, func() error, error)
}

// TransportFactory builds a transport for a pairing at a resolved address.
type TransportFactory func(p SensorPairing, addr string) (SensorTransport, error)

// clockTransport is a transport that pings its source on the connection the
// frames come over and hands on each ping the source answered. The function
// is set before the stream is opened; without one the transport does not ping.
//
// Only the raw-TCP transport is one: it exchanges SensorLink envelopes, which
// carry the Ping. The gRPC stream brings SensorData only. WendyCom has its own
// ping command, whose response has no field for the board's clock yet; with
// one, wendycomTransport.streamFrames is where it would run
// sensorlink.RunPings and hand on a sensorlink.ClockBracket per response.
type clockTransport interface {
	setClockBrackets(func(sensorlink.ClockBracket))
}

// tcpTransport wraps the Plan 1 raw-TCP Connect (the MCU path).
type tcpTransport struct {
	d         Dialer
	addr      string
	bracketed func(sensorlink.ClockBracket)
}

func (t *tcpTransport) setClockBrackets(bracketed func(sensorlink.ClockBracket)) {
	t.bracketed = bracketed
}

func NewTCPTransport(d Dialer, addr string) SensorTransport { return &tcpTransport{d: d, addr: addr} }

func (t *tcpTransport) FetchManifest(ctx context.Context) (*sensorlinkpb.SensorManifest, error) {
	s, err := Connect(ctx, t.d, t.addr, nil)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.Manifest, nil
}

func (t *tcpTransport) Stream(ctx context.Context, channels []uint32) (<-chan *sensorlink.SensorFrame, func() error, error) {
	s, err := Connect(ctx, t.d, t.addr, channels)
	if err != nil {
		return nil, nil, err
	}
	return s.Frames, s.Close, nil
}

// TCP sessions own their connections; FetchManifest and the stream closer release them.
func (t *tcpTransport) Close() error { return nil }

func (t *tcpTransport) streamFrames(ctx context.Context, channels []uint32, frames frameSink) (func() error, error) {
	s, err := connectFrames(ctx, t.d, t.addr, channels, frames, t.bracketed)
	if err != nil {
		return nil, err
	}
	return s.Close, nil
}
