//go:build !js

package cloudenroll

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
)

func TestUSBEnrollmentProxyForwardsTLSAndRestrictsDestinations(t *testing.T) {
	const directory = "https://acme.test.example/11111111-1111-4111-8111-111111111111/acme/directory"
	allowed, err := enrollmentproxy.Authorities(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) != 2 || allowed["acme.test.example:443"] == "" || allowed["est.test.example:443"] == "" {
		t.Fatalf("PKI authorities = %v", allowed)
	}
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			t.Error("device request did not reach PKI over TLS")
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	t.Cleanup(tlsServer.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	var dials atomic.Int32
	proxy := &enrollmentCONNECTProxy{
		ctx: ctx, peer: netip.MustParseAddr("127.0.0.1"), allowed: allowed, slots: make(chan struct{}, 2),
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			if addr != "acme.test.example:443" && addr != "est.test.example:443" {
				t.Errorf("proxy attempted unapproved destination %q", addr)
				return nil, errors.New("unapproved test destination")
			}
			return (&net.Dialer{}).DialContext(ctx, network, tlsServer.Listener.Addr().String())
		},
	}
	proxy.serve(listener)
	transport := tlsServer.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: listener.Addr().String()})
	// Keep the fixture's authenticated TLS identity while routing two logical
	// PKI hosts to the same TLS server.
	transport.TLSClientConfig.ServerName = "example.com"
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	for _, target := range []string{directory, "https://est.test.example/.well-known/est/cacerts"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || string(data) != req.URL.Path {
			t.Fatalf("PKI response = %d %q, %v", resp.StatusCode, data, err)
		}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://unrelated.test.example/", nil)
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("proxy connected to an unrelated destination")
	}
	foreignPeer := httptest.NewRequest(http.MethodConnect, "acme.test.example:443", nil)
	foreignPeer.RemoteAddr = "127.0.0.2:12345"
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, foreignPeer)
	if rec.Code != http.StatusForbidden || dials.Load() != 2 {
		t.Fatalf("foreign peer response = %d, upstream dials = %d", rec.Code, dials.Load())
	}
}

func TestUSBEnrollmentProxyClosesActiveTunnelOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstream, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	proxy := &enrollmentCONNECTProxy{
		ctx: ctx, peer: netip.MustParseAddr("127.0.0.1"),
		allowed: map[string]string{"acme.test.example:443": "acme.test.example:443"}, slots: make(chan struct{}, 1),
		dial: func(context.Context, string, string) (net.Conn, error) { return upstream, nil },
	}
	proxy.serve(listener)
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	const connect = "CONNECT acme.test.example:443 HTTP/1.1\r\nHost: acme.test.example:443\r\n\r\n"
	if _, err := io.WriteString(conn, connect); err != nil {
		t.Fatal(err)
	}
	const connected = "HTTP/1.1 200 Connection Established\r\n\r\n"
	reply := make([]byte, len(connected))
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != connected {
		t.Fatalf("proxy reply = %q, %v", reply, err)
	}
	cancel()
	if _, err := conn.Read(reply); !errors.Is(err, io.EOF) {
		t.Fatalf("live tunnel stayed open after cancellation: %v", err)
	}
}
