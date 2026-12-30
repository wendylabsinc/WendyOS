package liteconnect

import (
	"context"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient/litetest"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/grpc"
)

func TestConnectEnrollmentRejectsNetworkTransports(t *testing.T) {
	connector := New()
	connector.Relay = func(context.Context, models.ExternalDevice, bool) (*grpc.ClientConn, context.Context, liteclient.RelayOptions, error) {
		t.Fatal("enrollment must not open a Cloud relay")
		return nil, nil, liteclient.RelayOptions{}, nil
	}
	for _, transport := range []string{"LAN", "BLE", "Cloud", "", "usb", "UART"} {
		t.Run(transport, func(t *testing.T) {
			client, err := connector.ConnectEnrollment(t.Context(), models.ExternalDevice{
				ConnectionInfo: map[string]string{"type": transport},
			})
			if client != nil {
				client.Close()
				t.Fatal("enrollment opened a network client")
			}
			if err == nil || !strings.Contains(err.Error(), "requires a USB connection") {
				t.Fatalf("expected USB requirement before transport handling, got %v", err)
			}
		})
	}
}

func TestConnectEnrollmentUsesUSBSerialTransport(t *testing.T) {
	connector := New()
	oldConnect := connectSerialFn
	t.Cleanup(func() { connectSerialFn = oldConnect })
	var connected bool
	connectSerialFn = func(_ context.Context, _ *liteclient.WendyLiteClient, port string) error {
		if port != "/dev/cu.usbmodem-test" {
			t.Fatalf("unexpected enrollment serial port %q", port)
		}
		connected = true
		return nil
	}
	client, err := connector.ConnectEnrollment(t.Context(), models.ExternalDevice{
		ConnectionInfo: map[string]string{
			"type":       "USB",
			"serialPort": "/dev/cu.usbmodem-test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if !connected {
		t.Fatal("enrollment did not open the USB serial connection")
	}
}

func TestMergedSelectionRechecksPhysicalBoardWhenRouteDisappears(t *testing.T) {
	connector := New()
	originalDirectory := readLiteMeshDirectory
	t.Cleanup(func() { readLiteMeshDirectory = originalDirectory })
	// The signed selector has disappeared since the picker built its row.
	readLiteMeshDirectory = func(context.Context) (sessionbroker.OperatorDirectory, error) {
		return sessionbroker.OperatorDirectory{Version: 1}, nil
	}
	port := filepath.Join(t.TempDir(), "test-tty")
	owner, err := serialsession.Acquire(t.Context(), port)
	if err != nil {
		t.Fatal(err)
	}
	l, err := owner.Listen()
	owner.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	for _, tc := range []struct {
		label, hardware, enrolled, tenant string
		wantMatch                         bool
	}{
		{"same board", "A", "device-A", "tenant-A", true},
		{"recycled port", "B", "device-B", "tenant-A", false},
		{"re-enrolled board", "A", "device-A", "tenant-B", false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			result := make(chan error, 1)
			go func() {
				conn, err := l.Accept()
				if err == nil {
					defer conn.Close()
					err = serveFallbackBoard(conn, tc.hardware, tc.enrolled, tc.tenant)
				}
				result <- err
			}()
			selected := models.ExternalDevice{MeshSelector: "selected-route", ConnectionInfo: map[string]string{
				"type": "USB", "serialPort": port, "deviceId": "A", "enrolledDeviceId": "device-A", "tenantId": "tenant-A",
			}}
			client, err := connector.Connect(t.Context(), selected)
			if client != nil {
				client.Close()
			}
			if (err == nil) != tc.wantMatch || (client != nil) != tc.wantMatch {
				t.Fatalf("connected: %t, error: %v", client != nil, err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			gate, err := serialsession.TryAcquire(port)
			if err != nil {
				t.Fatal("fallback retained the reservation", err)
			}
			gate.Close()
		})
	}
}

func serveFallbackBoard(c net.Conn, hardware, enrolled, tenant string) error {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	var op [1]byte
	if _, err := io.ReadFull(c, op[:]); err != nil {
		return err
	}
	if op[0] != serialsession.Manage {
		return fmt.Errorf("unexpected USB operation %d", op[0])
	}
	if _, err := c.Write([]byte{op[0], 0, 0, 0, 2, 0, 0, 0, 1}); err != nil {
		return err
	}
	for i := 0; i < 2; i++ {
		message, err := litetest.Read(c)
		if err != nil {
			return err
		}
		cmd := message.GetCommand()
		response := &pb.WendyComResponse{RequestId: cmd.GetRequestId()}
		switch {
		case cmd.GetGetDeviceIdentity() != nil:
			response.Data = &pb.WendyComResponse_DeviceIdentity{DeviceIdentity: &pb.WendyComDeviceIdentity{Id: hardware, EnrolledDeviceId: enrolled}}
		case cmd.GetEnrollmentChallenge().GetStatusOnly():
			response.Data = &pb.WendyComResponse_EnrollmentChallenge{EnrollmentChallenge: &pb.WendyComEnrollmentChallenge{Enrolled: true, DeviceId: enrolled, TenantId: tenant}}
		default:
			return fmt.Errorf("received a management command before identity verification: %T", cmd.GetParams())
		}
		if err := litetest.Write(c, &pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: response}}); err != nil {
			return err
		}
	}
	return nil
}
