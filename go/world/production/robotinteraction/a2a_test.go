package robotinteraction

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/internal/cli/agentservice"
)

// The endpoint and its token are dedicated to one commissioned sender. The
// durable queue's runner has no generic transport-principal context; binding a
// shared endpoint to the request body's claimed sender would be an auth bug.
func TestRealA2APlanningTaskBindsCommissionedSenderAndRefusesHandoff(t *testing.T) {
	_, manager, request := setup(t, false)
	h := Handler{Manager: manager, RobotID: "helper", Decide: func(context.Context, Request) (bool, string) { return true, "" }}
	execute, err := h.ExecutorForPeer("requester")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	service, err := agentservice.Open(agentservice.Config{Name: "helper", Profile: "device-reasoning", Workspace: dir, ReadOnly: true, TaskTimeoutSeconds: 5}, dir, execute)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- service.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		service.Close()
	}()
	var authenticated http.Handler
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { authenticated.ServeHTTP(w, r) }))
	defer server.Close()
	token := rand.Text()
	authenticated, err = service.Handler(server.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	client := &a2a.Client{URL: server.URL, Token: token, HTTP: server.Client()}
	send := func(r Request) a2a.Task {
		t.Helper()
		wire, err := EncodeA2A(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		wire.Configuration.ReturnImmediately = false
		response, err := client.Send(ctx, wire)
		if err != nil || response.Task == nil {
			t.Fatal(response, err)
		}
		return *response.Task
	}
	task := send(request)
	if task.Status.State != a2a.Completed || len(task.Artifacts) != 1 {
		t.Fatalf("planning task %+v", task)
	}
	var result struct {
		Stage           string `json:"stage"`
		State           State  `json:"state"`
		HelpCompleted   bool   `json:"help_completed"`
		ItemTransferred bool   `json:"item_transferred"`
	}
	if err = json.Unmarshal([]byte(task.Artifacts[0].Parts[0].Text), &result); err != nil {
		t.Fatal(err)
	}
	if result.Stage != "rendezvous_plan" || result.State.Phase != Approaching || result.State.Goal == nil || result.HelpCompleted || result.ItemTransferred {
		t.Fatalf("planning was confused with physical action %+v", result)
	}
	spoof := request
	spoof.ID = "spoof"
	spoof.FromID = "other-robot"
	if task = send(spoof); task.Status.State != a2a.Failed {
		t.Fatalf("payload sender was trusted %+v", task)
	}
	handoff := request
	handoff.ID = "handoff"
	handoff.Kind = Handoff
	handoff.HelpSkill = ""
	handoff.ObjectID = "can-42"
	handoff.ObjectMassKG = .2
	task = send(handoff)
	if task.Status.State != a2a.Completed || len(task.Artifacts) != 1 {
		t.Fatal(task)
	}
	if err = json.Unmarshal([]byte(task.Artifacts[0].Parts[0].Text), &result); err != nil {
		t.Fatal(err)
	}
	if result.State.Phase != Rejected || result.State.Reason != "gripper capability missing" || result.ItemTransferred {
		t.Fatal(result)
	}
	client.Token = "wrong-token"
	wire, _ := EncodeA2A(ctx, request)
	if _, err = client.Send(ctx, wire); err == nil {
		t.Fatal("unauthenticated task reached endpoint")
	}
}
