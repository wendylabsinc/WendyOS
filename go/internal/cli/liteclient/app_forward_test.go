package liteclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wendypb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/protobuf/proto"
)

func appForwardPeer(t *testing.T, respond func([]byte) []byte) *WendyLiteClient {
	t.Helper()
	c, peer := connectedOverPipe(t)
	c.peerCert = &x509.Certificate{} // authentication is covered by relay TLS tests
	go func() {
		for {
			var h [8]byte
			if _, err := io.ReadFull(peer, h[:]); err != nil {
				return
			}
			b := make([]byte, binary.BigEndian.Uint16(h[6:]))
			if _, err := io.ReadFull(peer, b); err != nil {
				return
			}
			r := respond(b)
			if r == nil {
				continue
			} // old firmware drains unknown categories
			binary.BigEndian.PutUint16(h[6:], uint16(len(r)))
			if _, err := peer.Write(append(h[:], r...)); err != nil {
				return
			}
		}
	}()
	return c
}

func TestAppForwardUnsupportedAndUntrusted(t *testing.T) {
	c, _ := connectedOverPipe(t)
	if _, err := c.OpenAppForwarder(context.Background()); err == nil {
		t.Fatal("unverified peer accepted")
	}
	c = appForwardPeer(t, func([]byte) []byte { return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := c.OpenAppForwarder(ctx); err == nil || !strings.Contains(err.Error(), "firmware must support") {
		t.Fatal(err)
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("unsupported client retained")
	}
}

func TestAppForwardInterleavesManagementAndCamera(t *testing.T) {
	c, peer := connectedOverPipe(t)
	c.peerCert = &x509.Certificate{}
	board := newDirectLink(peer)
	frames := make(chan uint32, 1)
	remove := c.AddSensorDataListener(func(d *sensorlinkpb.SensorData) { frames <- d.FrameSeq })
	defer remove()
	go func() {
		for {
			var h [8]byte
			if _, err := io.ReadFull(peer, h[:]); err != nil {
				return
			}
			b := make([]byte, binary.BigEndian.Uint16(h[6:]))
			if _, err := io.ReadFull(peer, b); err != nil {
				return
			}
			if h[2] == appForwardCategory {
				// Camera delivery immediately before the forwarding reply uses
				// the very same reader; neither category can consume the other.
				_ = board.send(&wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_SensorData{SensorData: &sensorlinkpb.SensorData{ChannelId: 1, FrameSeq: 42}}})
				_ = board.sendFrame(appForwardCategory, []byte{appProbe, 0, appOK, 1})
			} else {
				msg := new(wendypb.WendyComMessage)
				if proto.Unmarshal(b, msg) != nil {
					return
				}
				_ = board.send(&wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_Response{Response: &wendypb.WendyComResponse{RequestId: msg.GetCommand().GetRequestId(), Result: wendypb.WendyComResult_WENDY_COM_RESULT_OK}}})
			}
		}
	}()
	if _, err := c.OpenAppForwarder(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(); err != nil {
		t.Fatal(err)
	}
	select {
	case seq := <-frames:
		if seq != 42 {
			t.Fatal(seq)
		}
	case <-time.After(time.Second):
		t.Fatal("camera frame lost")
	}
}

func TestAppForwardPartialWritesAndMalformedReply(t *testing.T) {
	var got []byte
	var malformed atomic.Bool
	c := appForwardPeer(t, func(b []byte) []byte {
		r := []byte{b[0], b[1], appOK}
		switch b[0] {
		case appProbe:
			return append(r, 1)
		case appWrite:
			n := min(17, len(b)-2)
			got = append(got, b[2:2+n]...)
			return append(r, 0, byte(n))
		case appRead:
			if !malformed.Load() {
				return []byte{appRead, b[1], appAgain}
			}
			return []byte{appWrite, b[1], appOK} // wrong operation
		}
		return r
	})
	f, err := c.OpenAppForwarder(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := f.Dial(context.Background(), 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	payload := bytes.Repeat([]byte("thermal"), 400)
	if n, err := conn.Write(payload); err != nil || n != len(payload) {
		t.Fatal(n, err)
	}
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("short writes lost or duplicated bytes")
	}
	malformed.Store(true)
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("malformed reply accepted")
	}
}

func TestAppForwardCloseAndDeadlinePreserveOtherFlow(t *testing.T) {
	c := appForwardPeer(t, func(b []byte) []byte {
		if b[0] == appProbe {
			return []byte{appProbe, 0, appOK, 1}
		}
		if b[0] == appRead {
			time.Sleep(2 * time.Millisecond)
			return []byte{b[0], b[1], appAgain}
		}
		return []byte{b[0], b[1], appOK}
	})
	f, err := c.OpenAppForwarder(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	one, err := f.Dial(context.Background(), 8080)
	if err != nil {
		t.Fatal(err)
	}
	two, err := f.Dial(context.Background(), 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	done := make(chan error, 1)
	go func() { _, err := one.Read(make([]byte, 1)); done <- err }()
	// Changing a deadline while Read is pending must wake it, not abort the
	// shared authenticated link or another browser connection.
	_ = one.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline ignored")
	}
	// The shared adapter allows resetting a read deadline without replacing
	// the flow; pending output and half-close remain usable.
	if err := one.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := one.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = one.Close()
	select {
	case <-c.Done():
		t.Fatal("one flow's timeout closed all flows")
	default:
	}
	if err := two.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	three, err := f.Dial(context.Background(), 8080)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, err := three.Read(make([]byte, 1)); done <- err }()
	if err := three.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed stream remained readable")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not interrupt read")
	}
}

type fixturePipe struct {
	io.ReadCloser
	io.WriteCloser
}

func (p fixturePipe) Close() error { _ = p.WriteCloser.Close(); return p.ReadCloser.Close() }

// Set LITE_APP_FORWARD_FIXTURE to the companion Lite repo's host fixture.
// This tests actual C socket forwarding against an HTTP server, not a second
// implementation of the protocol in Go. TLS/Cloud authorization are covered
// separately; no device or Cloud service is contacted here.
func TestAppForwardFirmwareHTTP(t *testing.T) {
	fixture := os.Getenv("LITE_APP_FORWARD_FIXTURE")
	if fixture == "" {
		t.Skip("set LITE_APP_FORWARD_FIXTURE to companion Lite host build")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; i < 5; i++ {
				fmt.Fprintf(w, "data: cell %d = 25.5°C\n\n", i)
				w.(http.Flusher).Flush()
			}
			return
		}
		if r.URL.Path == "/upgrade" {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: thermal-test\r\n\r\n")
			_ = buf.Flush()
			_, _ = io.Copy(conn, buf)
			return
		}
		_, _ = io.Copy(w, r.Body)
	}))
	defer server.Close()
	_, portString, _ := net.SplitHostPort(server.Listener.Addr().String())
	port, _ := strconv.Atoi(portString)
	proc := exec.Command(fixture, portString)
	input, err := proc.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := proc.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	proc.Stderr = os.Stderr
	if err = proc.Start(); err != nil {
		t.Fatal(err)
	}
	c := NewWendyLiteClient()
	c.link = newDirectLink(fixturePipe{output, input})
	c.peerCert = &x509.Certificate{}
	c.startReadLoop()
	t.Cleanup(func() {
		_ = c.Close()
		if err := proc.Wait(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	f, err := c.OpenAppForwarder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Dial(ctx, 5054); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatal("management port", err)
	}
	var flows []net.Conn
	for i := 0; i < 4; i++ {
		conn, err := f.Dial(ctx, uint16(port))
		if err != nil {
			t.Fatal(err)
		}
		flows = append(flows, conn)
	}
	full, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	if _, err = f.Dial(full, uint16(port)); err == nil {
		t.Fatal("fifth flow admitted")
	}
	stop()
	for _, conn := range flows {
		_ = conn.Close()
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return f.Dial(ctx, uint16(port)) }}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	payload := strings.Repeat("thermal cells 🟦🟨🟥\n", 300)
	var workers sync.WaitGroup
	for i := 0; i < 3; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 5; j++ {
				resp, err := client.Post("http://lite/", "text/plain", strings.NewReader(payload))
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil || string(body) != payload {
					t.Errorf("HTTP body mismatch: %d bytes, %v", len(body), err)
					return
				}
			}
		}()
	}
	workers.Wait()
	resp, err := client.Get("http://lite/stream")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || bytes.Count(body, []byte("data:")) != 5 {
		t.Fatal(string(body), err)
	}
	conn, err := f.Dial(ctx, uint16(port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = io.WriteString(conn, "GET /upgrade HTTP/1.1\r\nHost: lite\r\nConnection: Upgrade\r\nUpgrade: thermal-test\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != 101 {
		t.Fatal(response, err)
	}
	if _, err = conn.Write([]byte("bidirectional")); err != nil {
		t.Fatal(err)
	}
	if err = conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(reader)
	if err != nil || string(body) != "bidirectional" {
		t.Fatal(string(body), err)
	}
}
