package liteclient

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

// The invoking client can reuse request IDs across processes. Only matching
// replies reach its private stream, and normal management leaves the carrier up.
func TestForegroundManagementUsesOwnerIDsAndLeavesCarrierOpen(t *testing.T) {
	usb, device := net.Pipe()
	client := NewWendyLiteClient()
	client.link = newDirectLink(usb)
	client.peerProtocolVersion = protocolVersion{2, 1}
	client.startReadLoop()
	defer client.Close()
	defer device.Close()
	fake := newDirectLink(device)
	var previous uint32
	for range 2 {
		local, server := net.Pipe()
		done := make(chan bool, 1)
		go func() {
			reset := false
			client.ServeUSBManagement(t.Context(), server, func() { reset = true })
			done <- reset
		}()
		var ack [9]byte
		local.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(local, ack[:]); err != nil || ack[0] != serialsession.Manage || binary.BigEndian.Uint32(ack[5:]) != 1 {
			t.Fatal(err)
		}
		peer := newDirectLink(local)
		ping := &pb.WendyComCommand{RequestId: 1, Params: &pb.WendyComCommand_Ping{Ping: &pb.WendyComPingParams{}}}
		if err := peer.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: ping}}); err != nil {
			t.Fatal(err)
		}
		m, err := fake.recv(time.Second)
		if err != nil {
			t.Fatal(err)
		}
		wire := m.GetCommand().GetRequestId()
		if wire == previous {
			t.Fatal("wire request ID reused")
		}
		if err := fake.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: &pb.WendyComResponse{RequestId: wire}}}); err != nil {
			t.Fatal(err)
		}
		m, err = peer.recv(time.Second)
		if err != nil || m.GetResponse().GetRequestId() != 1 {
			t.Fatal("wrong foreground reply", err)
		}
		previous = wire
		local.Close()
		if <-done {
			t.Fatal("clean read retired carrier")
		}
	}
}
func TestForegroundTracksUnfinishedFirmwareUpload(t *testing.T) {
	f := foreground{ids: map[uint32]uint32{}, events: map[uint32]uint32{}, sensors: map[uint32]bool{}, frames: make(chan *pb.WendyComMessage), cancel: func() {}}
	c := NewWendyLiteClient()
	msg := &pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: &pb.WendyComCommand{RequestId: 1, Params: &pb.WendyComCommand_AppPushBegin{AppPushBegin: &pb.WendyComAppPushBeginParams{}}}}}
	if err := f.prepare(c, msg); err != nil || !f.transfer {
		t.Fatal("upload ownership missing", err)
	}
}
