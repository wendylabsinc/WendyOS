package litesim

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"github.com/wendylabsinc/wendy/go/simulator"
	"google.golang.org/protobuf/proto"
)

func TestCreateFromLocalFirmware(t *testing.T) {
	root := t.TempDir()
	store := &vm.Store{Root: root}
	opts := simulator.CreateOptions{Name: "lite", Image: filepath.Join(root, "image.bin")}
	data := make([]byte, 65536)
	data[0] = 0xe9
	binary.LittleEndian.PutUint16(data[12:], 13)
	entry := data[litefirmware.TableOffset:]
	binary.LittleEndian.PutUint16(entry, litefirmware.EntryMagic)
	binary.LittleEndian.PutUint32(entry[4:], 0xf000)
	binary.LittleEndian.PutUint32(entry[8:], 0x1000)
	copy(entry[12:], "wendy_conf")
	if err := os.WriteFile(opts.Image, data, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := Create(t.Context(), store, opts)
	if err != nil {
		t.Fatal(err)
	}
	if info.Profile != vm.ProfileWendyLite || info.State != "stopped" || info.Source != "local" {
		t.Fatalf("simulator %+v", info)
	}
	// Local images remain untouched even if the guest changes credentials.
	for path, want := range map[string]string{opts.Image: "\x00\x00\x00\x00", store.DiskPath(opts.Name): "WYC0"} {
		got, err := os.ReadFile(path)
		if err != nil || len(got) < 0xf004 || string(got[0xf000:0xf004]) != want {
			t.Fatalf("unexpected configuration for %s: %v", path, err)
		}
	}
}

func TestCreateCancellationLeavesNoGuest(t *testing.T) {
	store := &vm.Store{Root: t.TempDir()}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Create(ctx, store, simulator.CreateOptions{Name: "lite"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("create: %v", err)
	}
	if _, err := os.Stat(store.Dir("lite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected VM directory: %v", err)
	}
}

func TestDefaultEmulatorNeverInstalls(t *testing.T) {
	e := Emulator{
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
		Dir:      func() (string, error) { return t.TempDir(), nil },
		Install:  func(context.Context, string) error { t.Fatal("install without consent"); return nil },
	}
	if _, err := e.Ensure(t.Context(), "darwin", "arm64"); err == nil || !strings.Contains(err.Error(), "install esp-emu") {
		t.Fatalf("expected actionable error, got %v", err)
	}
}

func TestConnectRejectsExternalAndInvalidAddresses(t *testing.T) {
	for _, addr := range []string{"192.0.2.1:5054", "local.invalid:5054", "127.0.0.1:0"} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		_, err := Connect(ctx, "lite", addr)
		cancel()
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("did not reject %s before dialing: %v", addr, err)
		}
	}
}

// Read the two frames a simulator receives before the host reports it ready.
// Echo the negotiated protocol version and answer the exact ping request ID.
func answerGuest(conn net.Conn) error {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	for step := 0; step < 2; step++ {
		var header [8]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return err
		}
		body := make([]byte, binary.BigEndian.Uint16(header[6:]))
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		var msg litepb.WendyComMessage
		if err := proto.Unmarshal(body, &msg); err != nil {
			return err
		}
		if step == 0 && msg.GetHandshake() == nil {
			return errors.New("expected handshake")
		}
		if step == 1 {
			cmd := msg.GetCommand()
			if cmd.GetPing() == nil {
				return errors.New("expected ping")
			}
			reply := &litepb.WendyComResponse{RequestId: cmd.GetRequestId(), Result: litepb.WendyComResult_WENDY_COM_RESULT_OK}
			var err error
			body, err = proto.Marshal(&litepb.WendyComMessage{Msg: &litepb.WendyComMessage_Response{Response: reply}})
			if err != nil {
				return err
			}
		}
		binary.BigEndian.PutUint16(header[6:], uint16(len(body)))
		if _, err := conn.Write(append(header[:], body...)); err != nil {
			return err
		}
	}
	// The readiness probe must release its socket before the app connects.
	_, err := io.Copy(io.Discard, conn)
	return err
}

func TestConnectProbesAndReleasesLocalGuest(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	certs := httptest.NewTLSServer(nil)
	certs.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			err = answerGuest(conn)
		}
		done <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	device, err := Connect(ctx, "lite", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	route := device.ConnectionInfo
	if device.ID != "vm:lite" || device.ProviderKey != "wendy-lite" || !device.IsWendyDevice || route["type"] != "LAN" || net.JoinHostPort(route["ip"], route["port"]) != ln.Addr().String() {
		t.Fatalf("unexpected route %+v", device)
	}
}
