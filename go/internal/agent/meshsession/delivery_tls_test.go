package meshsession

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func deliveryListener(t *testing.T, target *localmesh.Credentials, admit DeliveryAdmission) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	server, err := NewServer(target, authorizerFunc(func(port uint16, _ func(string) (net.Conn, error)) (net.Conn, error) {
		t.Errorf("delivery reached TCP port admission for %d", port)
		return nil, ErrDenied
	}))
	if err != nil {
		t.Fatal(err)
	}
	listener := NewApplicationListener()
	done := make(chan error, 1)
	go func() {
		if admit == nil {
			done <- server.ServeCloudTLS(t.Context(), listener)
		} else {
			done <- server.ServeCloudDeliveryTLS(t.Context(), listener, admit)
		}
	}()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("delivery listener did not stop")
		}
	})
	return func(ctx context.Context, _, _ string) (net.Conn, error) { return listener.Dial(ctx) }
}

type deliveryPipe struct {
	net.Conn
	revoked chan struct{}
}

func (p *deliveryPipe) Done() <-chan struct{} { return p.revoked }

func TestCloudDeliveryTLSBindsPeerAndSession(t *testing.T) {
	a, b, c := fixtureCredentialsWithThird(t)
	session := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 32))
	pipe, app := net.Pipe()
	defer app.Close()
	revoked := make(chan struct{})
	dial := deliveryListener(t, b, func(ctx context.Context, leaf *x509.Certificate, id string) (net.Conn, error) {
		if !bytes.Equal(leaf.Raw, a.Certificate.Certificate[0]) || id != session || ctx.Err() != nil {
			return nil, ErrDenied
		}
		return &deliveryPipe{pipe, revoked}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if conn, err := DialDeliveryTLSWithDialer(ctx, c, b.Device, session, dial); conn != nil || !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong client leaf: %v", err)
	}
	if conn, err := DialDeliveryTLSWithDialer(ctx, a, b.Device, strings.Repeat("A", 43), dial); conn != nil || !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong session: %v", err)
	}
	if conn, err := DialDeliveryTLSWithDialer(ctx, a, c.Device, session, dial); conn != nil || err == nil {
		t.Fatal("wrong target pin accepted")
	}
	conn, err := DialDeliveryTLSWithDialer(ctx, a, b.Device, session, dial)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel() // Only setup uses the caller's context.
	go func() { _, _ = io.Copy(app, app) }()
	tlsEcho(t, conn, bytes.Repeat([]byte("build"), 5000))
	close(revoked)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("revoked delivery did not close: %v", err)
	}
}

func TestCloudDeliveryTLSDisabledByDefault(t *testing.T) {
	a, b := fixtureCredentials(t)
	session := strings.Repeat("A", 43)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := deliveryListener(t, b, nil)
	if conn, err := DialDeliveryTLSWithDialer(ctx, a, b.Device, session, dial); conn != nil || !errors.Is(err, ErrDenied) {
		t.Fatalf("default Cloud listener: %v", err)
	}
	auth := &countingAuthorizer{}
	_, address := startTLSAppTest(t, b, auth)
	dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", address.String())
	}
	if conn, err := DialDeliveryTLSWithDialer(ctx, a, b.Device, session, dial); conn != nil || !errors.Is(err, ErrDenied) || auth.calls.Load() != 0 {
		t.Fatalf("native listener: %v, port calls %d", err, auth.calls.Load())
	}
}

func TestCloudDeliveryTLSRejectsMalformedRequests(t *testing.T) {
	a, b := fixtureCredentials(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := deliveryListener(t, b, func(context.Context, *x509.Certificate, string) (net.Conn, error) {
		t.Error("malformed request reached admission")
		return nil, ErrDenied
	})
	noDial := func(context.Context, string, string) (net.Conn, error) {
		t.Error("invalid delivery session dialed")
		return nil, ErrDenied
	}
	id := strings.Repeat("A", 42)
	for _, invalid := range []string{"", id, id + "==", id + "\n", id + "+", id + "B"} {
		if conn, err := DialDeliveryTLSWithDialer(ctx, a, b.Device, invalid, noDial); conn != nil || err == nil {
			t.Fatalf("accepted invalid delivery session %q", invalid)
		}
	}
	address := netip.AddrPortFrom(b.Device.MeshAddress(), TLSPort)
	for _, hello := range []string{"WBD1\x00\x00", "WBD1\x00\x2a" + id, "WBD1\x00\x2b" + id + "=", "WBD1\x00\x2b" + id + "B", "WBD2\x00\x2b" + id + "A"} {
		if conn, err := dialTLSHello(ctx, a, b.Device, address, []byte(hello), nil, dial); conn != nil || err == nil {
			t.Fatalf("malformed hello accepted %q", hello)
		}
	}
}
