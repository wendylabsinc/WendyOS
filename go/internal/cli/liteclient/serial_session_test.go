package liteclient

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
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
func TestBoardReplacedWhileConnectingReportsAClosedClient(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tty")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	client := NewWendyLiteClient()
	host, device := net.Pipe()
	defer device.Close()
	err := client.connectPhysicalSession(t.Context(), path, false, func() error {
		client.link = newDirectLink(host)
		client.startReadLoop()
		// The board re-enumerates as a new device node at the same path.
		// Create the replacement before the old node is freed so the
		// filesystem cannot reuse its inode.
		replacement := path + ".new"
		if err := os.WriteFile(replacement, nil, 0600); err != nil {
			return err
		}
		return os.Rename(replacement, path)
	})
	if !errors.Is(err, ErrSelectedBoardChanged) || !errors.Is(err, ErrSerialPortUnavailable) {
		t.Fatalf("replaced board returned %v", err)
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("client opened on the replaced board stayed open")
	}
}

func TestForegroundCommandReturnsBusyWhileLogsOwnBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tty")
	lease, err := serialsession.Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	client := NewWendyLiteClient()
	err = client.connectPhysicalSession(t.Context(), path, false, func() error {
		t.Fatal("opened a reserved port")
		return nil
	})
	if !errors.Is(err, serialsession.ErrBusy) {
		t.Fatalf("foreground command returned %v", err)
	}
}

func TestForegroundLogExitDetachesWithoutRetiringCarrier(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		client, device := connectedOverPipe(t)
		device.SetDeadline(time.Now().Add(5 * time.Second))
		firmware := newDirectLink(device)
		local, server := net.Pipe()
		local.SetDeadline(time.Now().Add(5 * time.Second))
		done := make(chan bool, 1)
		go func() {
			reset := false
			client.ServeUSBManagement(t.Context(), server, func() { reset = true })
			done <- reset
		}()
		var ack [9]byte
		if _, err := io.ReadFull(local, ack[:]); err != nil {
			t.Fatal(err)
		}
		peer := newDirectLink(local)
		send := func(cmd *pb.WendyComCommand) {
			t.Helper()
			if err := peer.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Command{Command: cmd}}); err != nil {
				t.Fatal(err)
			}
		}
		reply := func(id uint32) {
			t.Helper()
			if err := firmware.send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: &pb.WendyComResponse{RequestId: id}}}); err != nil {
				t.Fatal(err)
			}
		}
		send(&pb.WendyComCommand{RequestId: 9, Params: &pb.WendyComCommand_ConsoleAttach{ConsoleAttach: &pb.WendyComConsoleAttachParams{EventId: 45}}})
		msg, err := firmware.recv(time.Second)
		if err != nil {
			t.Fatal(err)
		}
		wire := msg.GetCommand().GetConsoleAttach().GetEventId()
		reply(msg.GetCommand().GetRequestId())
		if _, err := peer.recv(time.Second); err != nil {
			t.Fatal(err)
		}
		if explicit {
			send(&pb.WendyComCommand{RequestId: 10, Params: &pb.WendyComCommand_ConsoleDetach{ConsoleDetach: &pb.WendyComConsoleDetachParams{EventId: 45}}})
		}
		local.Close()
		msg, err = firmware.recv(time.Second)
		if err != nil || msg.GetCommand().GetConsoleDetach().GetEventId() != wire {
			t.Fatal("missing wire detach", err)
		}
		reply(msg.GetCommand().GetRequestId())
		select {
		case reset := <-done:
			if reset {
				t.Fatalf("log exit retired carrier (explicit detach %v)", explicit)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("log exit did not finish")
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
