package agentservice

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

// Exercise two independent agent services over real HTTPS sockets. This is a
// transport/application test, not a radio, model-quality, or physical trial.
func TestTwoAgentsObserveRetryCancelAndRestart(t *testing.T) {
	c := testConfig(t)
	c.ReadOnly = true
	c.Embodiment = &a2a.Embodiment{Kind: "physical", RobotType: "go2"}
	directory := t.TempDir()
	var observations atomic.Int32
	worker := func(ctx context.Context, prompt string) (string, error) {
		observations.Add(1)
		if prompt == "wait" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "Observed green apple; captured_at=2026-12-06T12:00:00Z; fixture, not a live observation", nil
	}
	receiver, err := Open(c, directory, worker)
	if err != nil {
		t.Fatal(err)
	}
	stop := run(t, receiver)
	defer func() {
		if stop != nil {
			stop()
			receiver.Close()
		}
	}()
	var handler http.Handler
	var drop atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/message:send" && drop.Swap(false) {
			// Commit the submission but lose its acknowledgement as on a dropped link.
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, r)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	credential := rand.Text()
	handler, err = receiver.Handler(server.URL, credential)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROBOT_PEER_TEST_TOKEN", credential)
	peer := chat.PeerSpec{URL: server.URL, CAFile: ca, TokenEnv: "ROBOT_PEER_TEST_TOKEN"}
	client, err := peer.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cards := chat.DiscoverPeers(ctx, map[string]chat.PeerSpec{"go2": peer})
	if len(cards) != 1 || !cards[0].Reachable || cards[0].Embodiment.Kind != "physical" {
		t.Fatal(cards)
	}
	senderConfig := testConfig(t)
	senderConfig.Embodiment = &a2a.Embodiment{Kind: "software"}
	sender := testService(t, senderConfig, func(ctx context.Context, prompt string) (string, error) {
		result, err := client.Send(ctx, request("sender-observation-1", prompt))
		if err != nil {
			return "", err
		}
		return result.Task.Artifacts[0].Parts[0].Text, nil
	})
	stopSender := run(t, sender)
	defer stopSender()
	task, err := sender.Submit(request("local-1", "observe"))
	if err != nil {
		t.Fatal(err)
	}
	completed, err := sender.Wait(ctx, task.ID)
	if err != nil || completed.Status.State != a2a.Completed || len(completed.Artifacts) != 1 {
		t.Fatal(completed, err)
	}
	req := request("retry-after-disconnect", "wait")
	req.Configuration.ReturnImmediately = true
	drop.Store(true)
	if _, err := client.Send(ctx, req); err == nil {
		t.Fatal("expected dropped acknowledgement")
	}
	duplicate, err := client.Send(ctx, req)
	if err != nil || duplicate.Task == nil {
		t.Fatal(duplicate, err)
	}
	canceled, err := client.Cancel(ctx, duplicate.Task.ID)
	if err != nil || canceled.Status.State != a2a.Canceled {
		t.Fatal(canceled, err)
	}
	stop()
	stop = nil
	if err := receiver.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(c, directory, worker)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	retry, err := restarted.Submit(req)
	if err != nil || retry.ID != canceled.ID || retry.Status.State != a2a.Canceled {
		t.Fatal(retry, err)
	}
	if observations.Load() > 2 {
		t.Fatalf("duplicate worker executions: %d", observations.Load())
	}
}

func TestReadOnlyConfigAndEmbodimentValidation(t *testing.T) {
	c := testConfig(t)
	c.ReadOnly = true
	c.AllowTools = []string{"robot_move"}
	if err := c.Validate(); err == nil {
		t.Fatal("read-only agent allowed motion")
	}
	c.AllowTools = nil
	c.Model = chat.ModelSpec{Provider: "local", Model: "test-model", BaseURL: "http://127.0.0.1:8080/v1"}
	for _, kind := range []string{"physical", "simulated", "software", "unknown"} {
		c.Embodiment = &a2a.Embodiment{Kind: kind}
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		opts, err := c.SessionOptions("wendy", t.TempDir())
		if !strings.Contains(opts.SystemInstructions, `"kind":"`+kind+`"`) {
			t.Fatal("agent lacks its own embodiment", opts.SystemInstructions)
		}
		if err != nil || opts.ApprovedTools == nil || len(opts.ApprovedTools) != 0 {
			t.Fatal("lost read-only policy", opts.ApprovedTools, err)
		}
	}
	c.Embodiment.Kind = "maybe-physical"
	if err := c.Validate(); err == nil {
		t.Fatal("accepted invalid embodiment")
	}
}

func TestConfigResolvesPeerCAPaths(t *testing.T) {
	c := testConfig(t)
	c.Peers = map[string]chat.PeerSpec{"robot": {URL: "https://robot.example", CAFile: "certs/ca.pem"}}
	file := filepath.Join(t.TempDir(), "agent.json")
	data, _ := json.Marshal(c)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Peers["robot"].CAFile != filepath.Join(filepath.Dir(file), "certs/ca.pem") {
		t.Fatal(loaded.Peers)
	}
}
