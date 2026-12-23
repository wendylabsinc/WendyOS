package a2a

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoveryUsesPrivateCAAndNeverSendsCredential(t *testing.T) {
	var endpoint string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("sent task credential during public discovery")
		}
		json.NewEncoder(w).Encode(AgentCard{Name: "robot", Skills: []AgentSkill{{ID: "observe"}}, SupportedInterfaces: []AgentInterface{{URL: endpoint, ProtocolBinding: "HTTP+JSON", ProtocolVersion: Version}}})
	}))
	defer server.Close()
	endpoint = server.URL
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClientWithOptions(endpoint, rand.Text(), ClientOptions{CAFile: ca, Direct: true})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.HTTP.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("Wendy Net must not use a proxy")
	}
	if _, err := client.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	endpoint = "https://different.example"
	if _, err := client.Discover(context.Background()); err == nil {
		t.Fatal("accepted different card origin")
	}
	untrusted, _ := NewClient(server.URL, rand.Text())
	defer untrusted.Close()
	if _, err := untrusted.Discover(context.Background()); err == nil {
		t.Fatal("accepted untrusted server")
	}
	transport := client.HTTP.Transport.(*http.Transport)
	transport.CloseIdleConnections()
	transport.TLSClientConfig.ServerName = "wrong-device.wendy.internal"
	if _, err := client.Discover(context.Background()); err == nil {
		t.Fatal("accepted wrong certificate identity")
	}
}

func TestResponseSizeAndTrailingJSONAreRejected(t *testing.T) {
	for _, body := range []string{`{} {}`, `{}` + strings.Repeat(" ", MaxResponseBytes)} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		client, _ := NewClient(server.URL, rand.Text())
		var result any
		if err := client.Do(context.Background(), "GET", "/tasks", nil, &result); err == nil {
			t.Error("accepted malformed/oversize response")
		}
		client.Close()
		server.Close()
	}
}

func TestEmbodimentIsExplicitAndOptional(t *testing.T) {
	card := AgentCard{Name: "physical-go2-robot"}
	e, err := card.Embodiment()
	if err != nil || e.Kind != "unknown" {
		t.Fatal("inferred embodiment from name", e, err)
	}
	for _, kind := range []string{"physical", "simulated", "software", "unknown"} {
		card.Capabilities.Extensions = []AgentExtension{{URI: EmbodimentExtension, Params: map[string]any{"kind": kind}}}
		e, err := card.Embodiment()
		if err != nil || e.Kind != kind {
			t.Fatal(e, err)
		}
	}
	for _, value := range []any{true, "robot", 3} {
		card.Capabilities.Extensions[0].Params["kind"] = value
		if _, err := card.Embodiment(); err == nil {
			t.Fatal("accepted malformed kind", value)
		}
	}
	card.Capabilities.Extensions = []AgentExtension{{URI: EmbodimentExtension}, {URI: EmbodimentExtension}}
	if _, err := card.Embodiment(); err == nil {
		t.Fatal("accepted ambiguous embodiment")
	}
}
