package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
)

func TestRemoteToolUsesConfiguredPeerAndBoundsDelegation(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/message:send" || r.Header.Get("Authorization") != "Bearer peer-token-at-least-16" {
			t.Error("wrong peer request")
		}
		var req a2a.SendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		depth, err := a2a.RequestDepth(req.Metadata)
		if err != nil || depth != 4 || req.Message.MessageID != "stable-id" || !req.Configuration.ReturnImmediately {
			t.Error("lost task metadata", req, err)
		}
		_ = json.NewEncoder(w).Encode(a2a.SendResponse{Task: &a2a.Task{ID: "remote-task"}})
	}))
	defer server.Close()
	t.Setenv("WENDY_TEST_PEER_TOKEN", "peer-token-at-least-16")
	s := &agentSupervisor{options: SessionOptions{DelegationDepth: 3, Peers: map[string]PeerSpec{"robot": {URL: server.URL, TokenEnv: "WENDY_TEST_PEER_TOKEN"}}}}
	call := ToolCall{Arguments: json.RawMessage(`{"peer":"robot","action":"send","request_id":"stable-id","prompt":"inspect"}`)}
	out, err := s.remote(context.Background(), call)
	if err != nil || !strings.Contains(out, "remote-task") || calls != 1 {
		t.Fatal(out, err, calls)
	}
	s.options.DelegationDepth = 4
	if _, err := s.remote(context.Background(), call); err == nil || calls != 1 {
		t.Fatal("delegation cycle was not bounded")
	}
}

func TestPeerValidationRequiresStrongConfiguredToken(t *testing.T) {
	peers := map[string]PeerSpec{"robot": {URL: "https://robot.example", TokenEnv: "WENDY_TEST_PEER_TOKEN"}}
	for _, token := range []string{"", "short", "long-but-invalid\ntoken"} {
		t.Setenv("WENDY_TEST_PEER_TOKEN", token)
		if err := ValidatePeers(peers); err == nil {
			t.Fatal("accepted invalid peer token")
		}
	}
}

func TestWendyNetPeerPinsDeviceAndRequiresPublishedPort(t *testing.T) {
	const id = "f00d0000-0000-4000-8000-000000000001"
	peer := PeerSpec{WendyNet: &WendyNetPeer{DeviceID: id, Port: 18787}, TokenEnv: "WENDY_TEST_PEER_TOKEN"}
	endpoint, err := peer.Endpoint()
	if err != nil || endpoint != "https://device-"+id+".wendy.internal:18787" {
		t.Fatal(endpoint, err)
	}
	t.Setenv(peer.TokenEnv, rand.Text())
	client, err := peer.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.HTTP.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("mesh client uses proxy")
	}
	for _, invalid := range []PeerSpec{
		{URL: "https://other.example", WendyNet: peer.WendyNet},
		{WendyNet: &WendyNetPeer{DeviceID: "friendly-name", Port: 8787}},
		{WendyNet: &WendyNetPeer{DeviceID: "00000000-0000-0000-0000-000000000000", Port: 8787}},
		{WendyNet: &WendyNetPeer{DeviceID: id, Port: 0}},
		{WendyNet: &WendyNetPeer{DeviceID: id, Port: 65536}},
	} {
		if _, err := invalid.Endpoint(); err == nil {
			t.Fatal("accepted invalid mesh peer", invalid)
		}
	}
}

func TestAgentPeersToolDistinguishesEmbodimentAndOfflinePeers(t *testing.T) {
	credential := rand.Text()
	t.Setenv("WENDY_TEST_PEER_TOKEN", credential)
	peers := map[string]PeerSpec{}
	for _, kind := range []string{"physical", "simulated", "software", "unknown"} {
		var endpoint string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("discovery leaked credential")
			}
			card := a2a.AgentCard{Name: "same-model-same-name", Skills: []a2a.AgentSkill{{ID: "observe"}}, SupportedInterfaces: []a2a.AgentInterface{{URL: endpoint, ProtocolVersion: a2a.Version, ProtocolBinding: "HTTP+JSON"}}}
			if kind != "unknown" {
				card.Capabilities.Extensions = []a2a.AgentExtension{{URI: a2a.EmbodimentExtension, Params: map[string]any{"kind": kind}}}
			}
			json.NewEncoder(w).Encode(card)
		}))
		defer server.Close()
		endpoint = server.URL
		peers[kind] = PeerSpec{URL: endpoint, TokenEnv: "WENDY_TEST_PEER_TOKEN"}
	}
	offline := httptest.NewServer(http.NotFoundHandler())
	offline.Close()
	peers["offline"] = PeerSpec{URL: offline.URL, TokenEnv: "WENDY_TEST_PEER_TOKEN"}
	s := &agentSupervisor{options: SessionOptions{Peers: peers}}
	out, err := s.discoverPeers(context.Background(), ToolCall{Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var results []PeerDiscovery
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 5 {
		t.Fatal(out)
	}
	for _, result := range results {
		if result.Peer == "offline" {
			if result.Reachable || result.Error == "" || result.Embodiment.Kind != "unknown" {
				t.Fatal(result)
			}
		} else if !result.Reachable || result.Embodiment.Kind != result.Peer {
			t.Fatal(result)
		}
	}
	if strings.Contains(out, credential) {
		t.Fatal("token in discovery result")
	}
	if _, err := s.discoverPeers(context.Background(), ToolCall{Arguments: json.RawMessage(`{"url":"https://unconfigured.example"}`)}); err == nil {
		t.Fatal("model supplied discovery endpoint")
	}
}
