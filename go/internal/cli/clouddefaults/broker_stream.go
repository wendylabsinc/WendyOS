package clouddefaults

import (
	"context"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc"
	"io"
	"net"
	"os"
)

func OpenBrokerTunnel(ctx context.Context, brokerConn *grpc.ClientConn, assetID int32, remotePort uint32) (net.Conn, error) {
	client := cloudpb.NewTunnelBrokerServiceClient(brokerConn)
	stream, err := client.ClientTunnel(ctx)
	if err != nil {
		return nil, fmt.Errorf("opening tunnel stream: %w", err)
	}

	if err := stream.Send(&cloudpb.ClientTunnelMessage{
		Content: &cloudpb.ClientTunnelMessage_Open{
			Open: &cloudpb.ClientTunnelOpen{
				AssetId: assetID,
				Host:    "localhost",
				Port:    remotePort,
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("sending tunnel open: %w", err)
	}

	return PipeBrokerTunnel(func() ([]byte, bool, error) {
		msg, err := stream.Recv()
		if err != nil {
			return nil, false, err
		}
		return msg.Payload, msg.HalfClose, nil
	}, func(payload []byte, halfClose bool) error {
		return stream.Send(&cloudpb.ClientTunnelMessage{Content: &cloudpb.ClientTunnelMessage_Data{Data: &cloudpb.TunnelData{Payload: payload, HalfClose: halfClose}}})
	}, stream.CloseSend), nil
}

func PipeBrokerTunnel(recv func() ([]byte, bool, error), send func([]byte, bool) error, closeSend func() error) net.Conn {
	local, remote := net.Pipe()
	// A non-EOF end of the broker stream is the broker's verdict on this
	// tunnel (unauthorized caller, asset offline, ...). Record it on the local
	// end so whatever rides on the pipe reports that verdict instead of a bare
	// EOF from the closed pipe.
	tunnel := NewBrokerTunnelConn(local)

	go func() {
		defer remote.Close()
		for {
			payload, halfClose, err := recv()
			if err != nil {
				tunnel.Fail(err)
				if os.Getenv("WENDY_TLS_DEBUG") != "" {
					fmt.Fprintf(terminaloutput.Stderr, "[tunnel-debug] broker stream closed: %v\n", err)
				}
				break
			}
			if len(payload) > 0 {
				if _, err := remote.Write(payload); err != nil {
					break
				}
			}
			if halfClose {
				break
			}
		}
	}()
	go RunTunnelUplink(remote, func(payload []byte, halfClose bool) error {
		err := send(payload, halfClose)
		if err == nil && len(payload) != 0 {
			if observe := tunnel.onPayloadSent.Load(); observe != nil {
				(*observe)()
			}
		}
		return err
	}, closeSend)
	return tunnel
}

// tunnelUplinkQueueSlots bounds the uplink queue: reads are ≤256KiB, so 128
// slots ≈ 32MB — 2× the tunneled conn's 16MB connection window, more than gRPC
// can have in flight before its own flow control pushes back. Derived from the
// window, not tuned: the queue only guarantees pipe writes (data AND the
// keepalive PING/ACK control frames queued behind them) keep completing while
// stream.Send is momentarily blocked on broker flow control.
const tunnelUplinkQueueSlots = 128

// tunnelUplinkItem is one unit of queued uplink work: either a data payload
// (halfClose false) or the terminal half-close marker (payload nil,
// halfClose true) — never both, mirroring net.Pipe's Read contract of never
// returning n>0 together with an error.
type tunnelUplinkItem struct {
	payload   []byte
	halfClose bool
}

// RunTunnelUplink pumps remote→broker through a bounded queue, decoupling
// remote.Read from send. Previously one goroutine did both, so a Send stalled
// on broker flow control blocked net.Pipe writes, starving the tunneled
// transport's keepalive until the ACK window tore the connection down
// mid-push (WDY-2433). Closes remote on send failure; closeSend after EOF
// drain.
//
// RunTunnelUplink itself is the sender — the sole toucher of send/closeSend,
// which also fixes a latent Send/CloseSend concurrency hazard from the old
// single-goroutine pump. It spawns one more goroutine, the reader — the sole
// toucher of remote.Read — which feeds the bounded queue. A full queue blocks
// the reader (and, transitively, remote.Read): that backpressure is
// intentional, not a bug.
func RunTunnelUplink(remote net.Conn, send func(payload []byte, halfClose bool) error, closeSend func() error) {
	q := make(chan tunnelUplinkItem, tunnelUplinkQueueSlots)

	go func() {
		buf := make([]byte, 256*1024)
		for {
			n, readErr := remote.Read(buf)
			if n > 0 {
				payload := make([]byte, n)
				copy(payload, buf[:n])
				q <- tunnelUplinkItem{payload: payload}
			}
			if readErr != nil {
				if readErr == io.EOF {
					q <- tunnelUplinkItem{halfClose: true}
				}
				close(q)
				return
			}
		}
	}()

	defer closeSend()
	for item := range q {
		if err := send(item.payload, item.halfClose); err != nil {
			// Sole toucher of remote.Close() on this path: unblocks any
			// caller mid-Write on the local pipe end instead of leaving it
			// hanging forever behind a reader that has nowhere left to send,
			// and unblocks the reader itself so it can close q and let this
			// drain loop (and the deferred closeSend) finish.
			remote.Close()
			for range q {
			}
			return
		}
	}
}
