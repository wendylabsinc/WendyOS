//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
)

func TestRejectsUICertificateConnections(t *testing.T) {
	for _, params := range []json.RawMessage{
		nil,
		json.RawMessage(`{"relay":"wss://untrusted.example/tunnel","certificate":{"pemPrivateKey":"test-only-key","organizationId":1},"assetId":1}`),
	} {
		b := &bridge{}
		value, err := b.handle(request{Method: "connect", Params: params})
		if value != nil || err == nil || !strings.Contains(err.Error(), "Direct certificate connections are disabled") {
			t.Fatalf("legacy connection must be rejected: value=%v, err=%v", value, err)
		}
		if b.conn != nil || b.life != nil {
			t.Fatal("legacy connection created a device session")
		}
	}
}

func TestValidUntil(t *testing.T) {
	b := &bridge{}
	for params, want := range map[string]time.Duration{
		``:                             60 * 24 * time.Hour,
		`{}`:                           60 * 24 * time.Hour,
		`{"validForSeconds":3600}`:     time.Hour,
		`{"validForSeconds":31536000}`: cloudrequest.MaxSigned,
	} {
		before := time.Now()
		value, err := b.handle(request{Method: "valid-until", Params: json.RawMessage(params)})
		if err != nil {
			t.Fatalf("%q: %v", params, err)
		}
		got := time.Unix(value.(map[string]any)["seconds"].(int64), 0)
		if got.Before(before.Add(want).Truncate(time.Second)) || got.After(time.Now().Add(want)) {
			t.Errorf("%q: valid until %s, want now + %s", params, got, want)
		}
	}
	for _, params := range []string{`{"validForSeconds":31536001}`, `{"validForSeconds":-1}`, `{"validForSeconds":18446744074}`,
		`{"validForSeconds":-9223372036854775808}`, `{"validForSeconds":-18446744073}`, `{"validForSeconds":1.5}`, `{"validForSeconds":"3600"}`} {
		if _, err := b.handle(request{Method: "valid-until", Params: json.RawMessage(params)}); err == nil {
			t.Errorf("%s was accepted", params)
		}
	}
}

func TestHeadAckVerify(t *testing.T) {
	raw, err := os.ReadFile("../../internal/shared/headack/testdata/device-signed-request-vectors-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Root    []byte `json:"root_cert_der_b64"`
		Vectors []struct {
			Name           string `json:"name"`
			Device         string `json:"device"`
			OrganizationID string `json:"organization_id"`
			Response       []byte `json:"response_b64"`
		} `json:"head_ack_read_vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	b := &bridge{}
	call := func(name string, kept any) (any, error) {
		for _, v := range file.Vectors {
			if v.Name == name {
				params, _ := json.Marshal(map[string]any{"response": v.Response, "rootDER": file.Root, "device": v.Device, "organizationId": v.OrganizationID, "kept": kept})
				return b.handle(request{Method: "head-ack-verify", Params: params})
			}
		}
		t.Fatalf("no vector %s", name)
		return nil, nil
	}
	value, err := call("last-head-ack-valid", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The page keeps the result as JSON and passes it back as kept.
	kept, _ := json.Marshal(value)
	var got struct {
		EntryID    int64     `json:"entryId"`
		ObservedAt time.Time `json:"observedAt"`
	}
	if err := json.Unmarshal(kept, &got); err != nil || got.EntryID != 42 || got.ObservedAt.Unix() != 1789999990 {
		t.Fatalf("verified %s, %v", kept, err)
	}
	if _, err := call("last-head-ack-valid", json.RawMessage(kept)); err != nil {
		t.Fatalf("same ack against its kept state: %v", err)
	}
	if _, err := call("head-below-ack-invalid", nil); err == nil || !strings.Contains(err.Error(), "head_below_ack") {
		t.Fatalf("head below ack: %v", err)
	}
	if _, err := call("never-acked-invalid", nil); err == nil || !strings.Contains(err.Error(), "never_acked") {
		t.Fatalf("never acked: %v", err)
	}
}

type recordingConn struct {
	net.Conn
	writes [][]byte
	short  bool
}

func (c *recordingConn) Write(p []byte) (int, error) {
	if c.short {
		return 1, nil
	}
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}
func TestHostedTransportBoundsMessages(t *testing.T) {
	wire := &recordingConn{}
	conn := &browserTransportConn{Conn: wire}
	payload := bytes.Repeat([]byte("w"), (2<<20)+11)
	n, err := conn.Write(payload)
	if err != nil || n != len(payload) || len(wire.writes) != 3 {
		t.Fatalf("write: %d %v, frames %d", n, err, len(wire.writes))
	}
	for _, frame := range wire.writes {
		if len(frame) > 1<<20 {
			t.Fatal("oversized frame")
		}
	}
	if !bytes.Equal(bytes.Join(wire.writes, nil), payload) {
		t.Fatal("byte stream changed")
	}
	wire.short = true
	if n, err := conn.Write(payload); n != 1 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write: %d %v", n, err)
	}
}
func TestHostedDialRejectsUnexpectedTargetBeforeNetwork(t *testing.T) {
	settings := browserauth.Settings{
		AuthBase: "https://auth.example", ClientID: "cloud-login",
		IdentityResource: "https://pki.example/identity", IdentityEndpoint: "https://identity.example/v1/identity/certificate",
		CloudResource: "https://cloud.example/api", CloudGRPC: "api.example:443", RelayIssuer: "https://api.example",
	}
	b := &bridge{auth: &browserauth.Session{Settings: &settings}}
	if conn, err := b.browserCloudDial(context.Background(), "localhost:443"); err == nil || conn != nil {
		t.Fatal("unexpected target accepted")
	}
}
