package liteclient

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	topology "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MeshTopology owns a private management session. A slow reader applies
// backpressure. Never skip a delta to catch up, even during shutdown.
func (c *WendyLiteClient) MeshTopology(ctx context.Context, req *pb.WendyComTopologyRequest, send func(*topology.TopologyFrame) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.requestIdGen.Add(1)
	done := make(chan struct{})
	sub, err := c.subscribeUntil(func(m *pb.WendyComMessage) bool {
		return m.GetResponse().GetRequestId() == id || m.GetEvent().GetMeshTopology().GetRequestId() == id
	}, 8, done)
	if err != nil {
		return err
	}
	active := false
	defer func() {
		close(done)
		c.unsubscribe(sub)
		if active {
			cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := c.cancelTopology(cancelCtx, id); err != nil {
				_ = c.Close()
			}
		}
	}()

	// Bound even the initial write. An acknowledged watch may then remain
	// silent indefinitely after its baseline, until something changes.
	first, cancel := context.WithTimeout(ctx, litetopology.AggregateBudget)
	defer cancel()
	stop := context.AfterFunc(first, func() { _ = c.link.close() })
	defer stop()
	cmd := &pb.WendyComCommand{RequestId: id, Params: &pb.WendyComCommand_MeshTopology{MeshTopology: req}}
	if err := c.link.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: cmd}}); err != nil {
		if first.Err() != nil {
			return first.Err()
		}
		return err
	}
	wait := first
	for {
		select {
		case <-wait.Done():
			return wait.Err()
		case msg, ok := <-sub.ch:
			if !ok {
				if wait.Err() != nil {
					return wait.Err()
				}
				return status.Error(codes.Unavailable, "WendyCom topology connection lost")
			}
			if !active {
				reply := msg.GetResponse()
				if reply == nil {
					return status.Error(codes.DataLoss, "topology event before acknowledgement")
				}
				if err := topologyResult(reply.Result); err != nil {
					return err
				}
				if !req.Watch {
					if reply.GetMeshTopology() == nil {
						return status.Error(codes.DataLoss, "missing topology snapshot")
					}
					return send(reply.GetMeshTopology())
				}
				active = true
				continue
			}
			event := msg.GetEvent().GetMeshTopology()
			if event == nil {
				return status.Error(codes.DataLoss, "unexpected topology reply")
			}
			if event.Frame == nil {
				active = false
				return topologyResult(event.Result)
			}
			if err := topologyResult(event.Result); err != nil {
				return err
			}
			if err := send(event.Frame); err != nil {
				return err
			}
			switch event.Frame.Snapshot {
			case topology.TopologyFrame_SNAPSHOT_COMPLETE, topology.TopologyFrame_SNAPSHOT_END:
				stop()
				wait = ctx
			}
		}
	}
}

func topologyResult(result pb.WendyComResult) error {
	switch result {
	case pb.WendyComResult_WENDY_COM_RESULT_OK:
		return nil
	case pb.WendyComResult_WENDY_COM_RESULT_BUSY:
		return status.Error(codes.ResourceExhausted, "topology request is busy or exceeds the device response budget")
	case pb.WendyComResult_WENDY_COM_RESULT_BAD_STATE:
		return status.Error(codes.Unavailable, "mesh topology not ready")
	default:
		return status.Errorf(codes.Unimplemented, "WendyCom mesh topology failed: %v", resultToError(result))
	}
}

func (c *WendyLiteClient) cancelTopology(ctx context.Context, id uint32) error {
	stop := context.AfterFunc(ctx, func() { _ = c.link.close() })
	defer stop()
	resp, err := c.sendCommandContext(ctx, &pb.WendyComCommand{RequestId: c.requestIdGen.Add(1), Params: &pb.WendyComCommand_MeshTopologyCancel{MeshTopologyCancel: &pb.WendyComTopologyCancel{RequestId: id}}}, 0)
	if err != nil {
		return err
	}
	return resultToError(resp.Result)
}
