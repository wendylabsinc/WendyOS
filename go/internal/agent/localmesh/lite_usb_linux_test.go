package localmesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"golang.org/x/sys/unix"
)

// The optional bridge is built from the matching Lite tree's WendyCom tests.
// stdin is a PTY, fd 3 carries the ciphertext at the C mesh actor boundary.
func openLiteUSBFixture(t *testing.T, ctx context.Context) (*liteclient.WendyLiteClient, net.Conn, func()) {
	t.Helper()
	bridge := os.Getenv("WENDY_LITE_USB_BRIDGE")
	if bridge == "" {
		t.Skip("set WENDY_LITE_USB_BRIDGE to Lite's routed_stream_success_test")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	input, output := os.NewFile(uintptr(pair[0]), "actor"), os.NewFile(uintptr(pair[1]), "peer")
	defer input.Close()
	defer output.Close()
	remote, err := net.FileConn(output)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bridge, "--usb-bridge")
	cmd.Stdin = master
	cmd.ExtraFiles = []*os.File{input}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	unplug := func() { _ = cmd.Process.Kill() }
	t.Cleanup(func() { remote.Close(); unplug(); _ = cmd.Wait() })
	client := liteclient.NewWendyLiteClient()
	if err := client.ConnectToUSBRelay(ctx, slave.Name()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client, remote, unplug
}

func TestLiteUSBInterop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, remote, unplug := openLiteUSBFixture(t, ctx)
	stream, err := client.OpenUSBMesh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	payload := bytes.Repeat([]byte{0x10, 'm', 0, 0xa5, 0x10, '_', 255}, 16384)
	go io.Copy(remote, remote)
	go func() { _, _ = stream.Write(payload) }()
	// Leave the TLS reader stalled until its bounded mailbox fills.
	time.Sleep(50 * time.Millisecond)
	for range 5 {
		if err := client.Ping(); err != nil {
			t.Fatal(err)
		}
	}
	logs, detach, err := client.ConsoleAttach(false, false)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "test-app")
	upload := make([]byte, 12*1024)
	for i := range upload {
		upload[i] = byte(i)
	}
	if err := os.WriteFile(file, upload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := client.PushApp(file, liteclient.AppTypeNative, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case chunk := <-logs:
		if string(chunk.Data) != "USB upload chunk received\n" {
			t.Fatalf("unexpected log %q", chunk.Data)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := detach(false); err != nil {
		t.Fatal(err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	actual := make([]byte, len(payload))
	if _, err := io.ReadFull(stream, actual); err != nil || !bytes.Equal(actual, payload) {
		t.Fatalf("USB bulk echo: %v", err)
	}
	unplug()
	if n, err := stream.Read(actual); n != 0 || err == nil {
		t.Fatal("missing unplug", n, err)
	}
}

func TestLiteUSBAuthenticatedRoute(t *testing.T) {
	a, b := testCredentials(t)
	camera := testCredentialsFor(t, testPrincipal(testTenantUUID, testDeviceCID))
	host := runStaleClockNode(t, t.TempDir(), a).node
	relay := runStaleClockNode(t, t.TempDir(), b).node
	source := runStaleClockNode(t, t.TempDir(), camera, func(n *Node) {
		n.advertisement.Platform = PlatformLite
		n.advertisement.AgentPort = 5054
		n.advertisement.Caps = []string{CapabilitySensors}
		n.advertisement.Services = nil
	}).node
	// Stand in for the independently authenticated ESP-NOW hop.
	stopCamera := connectTestNodesFor(t, relay, source, 2*time.Minute)
	defer stopCamera()
	waitForPeerRoute(t, relay, camera.Device, 30*time.Second)
	for _, mode := range []string{"wrong-hint", "wrong-tenant", "join", "rejoin"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			var stream, remote net.Conn
			var unplug func()
			var client *liteclient.WendyLiteClient
			if os.Getenv("WENDY_LITE_USB_BRIDGE") != "" {
				client, remote, unplug = openLiteUSBFixture(t, ctx)
				var err error
				stream, err = client.OpenUSBMesh(ctx)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				left, right := net.Pipe()
				stream, remote = bufferedStaleClockConn(left), bufferedStaleClockConn(right)
				unplug = func() { stream.Close() }
			}
			defer stream.Close()
			config, err := b.PeerTLS(a.Device)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "wrong-tenant" {
				foreign := testCredentialsFor(t, testPrincipal(testOtherTenant, testDeviceBID))
				config.Certificates = []tls.Certificate{foreign.Certificate}
				config.GetCertificate = nil
			} else {
				b.ConfigureTLSServer(config)
			}
			config.NextProtos = []string{StreamALPN}
			server := tls.Server(remote, config)
			defer remote.Close()
			serverEnd := make(chan error, 1)
			go func() {
				if err := server.HandshakeContext(ctx); err != nil {
					serverEnd <- err
					return
				}
				serverEnd <- relay.AttachStream(WithCarrier(ctx, CarrierLiteUSB), a.Device, server, 64)
			}()
			hint := b.Device
			if mode == "wrong-hint" {
				hint = camera.Device
			}
			end := make(chan error, 1)
			go func() { end <- host.AttachLiteUSB(ctx, hint, stream) }()
			if mode == "wrong-hint" || mode == "wrong-tenant" {
				if err := <-end; err == nil || len(host.Snapshot().Links) != 0 {
					t.Fatal("wrong relay admitted", err)
				}
				return
			}
			waitForPeerRoute(t, host, b.Device, 30*time.Second)
			for {
				reached := false
				for _, r := range host.Snapshot().ForwardingRoutes {
					if !r.Unreachable && !r.Local && r.Prefix.Addr() == camera.Device.MeshAddress() {
						reached = true
						break
					}
				}
				if reached {
					break
				}
				select {
				case err := <-end:
					t.Fatalf("USB attachment ended before transit route: %v", err)
				case <-ctx.Done():
					t.Fatal("camera route missing", host.Snapshot())
				case <-time.After(20 * time.Millisecond):
				}
			}
			snapshot := host.Snapshot()
			found := slices.ContainsFunc(snapshot.Devices, func(m Manifest) bool {
				return m.Device == camera.Device.UUID() && m.Platform == PlatformLite && m.AgentTransport == AgentMTLS && m.AgentPort == 5054 && slices.Contains(m.Caps, CapabilitySensors)
			})
			if !found {
				t.Fatal("missing original camera endpoint on the host")
			}
			links := snapshot.Links
			if len(links) != 1 || links[0].Transport != CarrierLiteUSB || links[0].Cost != 64 || links[0].Device != b.Device {
				t.Fatalf("host links: %+v", links)
			}
			if client != nil {
				if err := client.Ping(); err != nil {
					t.Fatal(err)
				}
			}
			unplug()
			select {
			case <-end:
			case <-ctx.Done():
				t.Fatal("host failed to retire USB stream")
			}
			select {
			case <-serverEnd:
			case <-ctx.Done():
				t.Fatal("relay failed to retire USB stream")
			}
		})
	}
}
