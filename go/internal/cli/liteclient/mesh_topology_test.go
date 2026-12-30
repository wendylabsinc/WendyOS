package liteclient

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	topology "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func watchEvent(id uint32, frame *topology.TopologyFrame) *pb.WendyComMessage {
	return &pb.WendyComMessage{Msg: &pb.WendyComMessage_Event{Event: &pb.WendyComEvent{Data: &pb.WendyComEvent_MeshTopology{MeshTopology: &pb.WendyComTopologyEvent{RequestId: id, Frame: frame}}}}}
}

func TestMeshTopologySession(t *testing.T) {
	for _, tc := range []string{"get", "watch", "busy", "disconnect", "cancel", "backpressure"} {
		t.Run(tc, func(t *testing.T) {
			client, device := connectedOverPipe(t)
			_ = device.SetDeadline(time.Now().Add(3 * time.Second))
			firmware := newDirectLink(device)
			watch := tc != "get" && tc != "busy"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			saw := make(chan *topology.TopologyFrame, 2)
			done := make(chan error, 1)
			stop := errors.New("stop")
			release := make(chan struct{})
			go func() {
				done <- client.MeshTopology(ctx, &pb.WendyComTopologyRequest{Watch: watch, Scope: &pb.WendyComTopologyRequest_Full{Full: &topology.GetFullLocalMeshTopologyRequest{}}}, func(f *topology.TopologyFrame) error {
					saw <- f
					if tc == "backpressure" {
						<-release
						return stop
					}
					return nil
				})
			}()
			msg, err := firmware.recv(time.Second)
			if err != nil || msg.GetCommand().GetMeshTopology().GetFull() == nil || msg.GetCommand().GetMeshTopology().Watch != watch {
				t.Fatalf("request %v, %v", msg, err)
			}
			id := msg.GetCommand().GetRequestId()
			baseline := &topology.TopologyFrame{Snapshot: topology.TopologyFrame_SNAPSHOT_COMPLETE}
			reply := &pb.WendyComResponse{RequestId: id}
			switch tc {
			case "busy":
				reply.Result = pb.WendyComResult_WENDY_COM_RESULT_BUSY
			case "get":
				reply.Data = &pb.WendyComResponse_MeshTopology{MeshTopology: baseline}
			}
			send := func(m *pb.WendyComMessage) {
				t.Helper()
				if err := firmware.send(m); err != nil {
					t.Fatal(err)
				}
			}
			send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: reply}})
			if watch {
				send(watchEvent(id+1, nil))
				send(watchEvent(id, baseline))
			}
			if tc != "busy" {
				select {
				case f := <-saw:
					if f.Snapshot != baseline.Snapshot {
						t.Fatal("missing baseline")
					}
				case <-time.After(time.Second):
					t.Fatal("no baseline")
				}
			}
			switch tc {
			case "disconnect":
				device.Close()
			case "watch":
				send(watchEvent(id, &topology.TopologyFrame{DropLink: []uint32{3}}))
				send(watchEvent(id, nil))
			case "cancel", "backpressure":
				if tc == "backpressure" {
					for range 9 {
						send(watchEvent(id, &topology.TopologyFrame{DropLink: []uint32{3}}))
					}
					close(release)
				} else {
					cancel()
				}
				end, err := firmware.recv(2 * time.Second)
				if err != nil || end.GetCommand().GetMeshTopologyCancel().GetRequestId() != id {
					t.Fatal("missing cancellation", end, err)
				}
				send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: &pb.WendyComResponse{RequestId: end.GetCommand().RequestId}}})
			}
			select {
			case err := <-done:
				switch tc {
				case "disconnect":
					if status.Code(err) != codes.Unavailable {
						t.Fatal(err)
					}
				case "busy":
					if status.Code(err) != codes.ResourceExhausted {
						t.Fatal(err)
					}
				case "cancel":
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case "backpressure":
					if !errors.Is(err, stop) {
						t.Fatal(err)
					}
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stalled")
			}
			if tc == "watch" && (len(saw) != 1 || (<-saw).DropLink[0] != 3) {
				t.Fatal("lost delta")
			}
		})
	}
}

func TestForegroundMeshTopologyIDs(t *testing.T) {
	c := NewWendyLiteClient()
	f := foreground{ids: map[uint32]uint32{}, closing: map[uint32]bool{}, frames: make(chan *pb.WendyComMessage, 2)}
	msg := &pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: &pb.WendyComCommand{RequestId: 22, Params: &pb.WendyComCommand_MeshTopology{MeshTopology: &pb.WendyComTopologyRequest{Watch: true}}}}}
	if err := f.prepare(c, msg); err != nil {
		t.Fatal(err)
	}
	wire := msg.GetCommand().RequestId
	if wire == 22 || !f.deliver(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: &pb.WendyComResponse{RequestId: wire}}}) || (<-f.frames).GetResponse().RequestId != 22 {
		t.Fatal("missing response")
	}
	if !f.deliver(watchEvent(wire, &topology.TopologyFrame{})) || (<-f.frames).GetEvent().GetMeshTopology().RequestId != 22 {
		t.Fatal("missing event")
	}
	closeMsg := &pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: &pb.WendyComCommand{RequestId: 23, Params: &pb.WendyComCommand_MeshTopologyCancel{MeshTopologyCancel: &pb.WendyComTopologyCancel{RequestId: 22}}}}}
	if err := f.prepare(c, closeMsg); err != nil || closeMsg.GetCommand().GetMeshTopologyCancel().RequestId != wire || f.deliver(watchEvent(wire, nil)) {
		t.Fatal("invalid cancellation", err)
	}
}

// A disappearing foreground before the watch ack must leave the shared
// USB mesh connection intact. The owner drains the ack and detaches only
// a subscription the board actually accepted.
func TestForegroundMeshTopologyExitBeforeAck(t *testing.T) {
	for _, result := range []pb.WendyComResult{pb.WendyComResult_WENDY_COM_RESULT_OK, pb.WendyComResult_WENDY_COM_RESULT_BUSY} {
		t.Run(result.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, device := connectedOverPipe(t)
				firmware := newDirectLink(device)
				device.SetDeadline(time.Now().Add(4 * time.Second))
				f := &foreground{ids: map[uint32]uint32{}, closing: map[uint32]bool{}, frames: make(chan *pb.WendyComMessage, 2), responses: make(chan struct{}, 1)}
				client.foreground.Store(f)
				defer client.foreground.Store(nil)
				cmd := &pb.WendyComCommand{RequestId: 9, Params: &pb.WendyComCommand_MeshTopology{MeshTopology: &pb.WendyComTopologyRequest{Watch: true}}}
				if err := f.prepare(client, &pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: cmd}}); err != nil {
					t.Fatal(err)
				}
				done := make(chan bool, 1)
				go func() { done <- f.finishConsole(t.Context(), client) }()
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("foreground retired carrier before pending watch ack")
				default:
				}
				reply := func(id uint32, result pb.WendyComResult) {
					t.Helper()
					if err := firmware.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: &pb.WendyComResponse{RequestId: id, Result: result}}}); err != nil {
						t.Fatal(err)
					}
				}
				reply(cmd.RequestId, result)
				if result == pb.WendyComResult_WENDY_COM_RESULT_OK {
					m, err := firmware.recv(time.Second)
					if err != nil || m.GetCommand().GetMeshTopologyCancel().GetRequestId() != cmd.RequestId {
						t.Fatal("expected cancellation with owner ID", m, err)
					}
					reply(m.GetCommand().GetRequestId(), pb.WendyComResult_WENDY_COM_RESULT_OK)
				}
				if !<-done {
					t.Fatal("reset shared USB carrier")
				}
			})
		})
	}
}
