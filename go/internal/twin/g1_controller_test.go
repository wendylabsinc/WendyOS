package twin

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func g1StateFixture() (g1Pose, g1MapperState) {
	var p g1Pose
	json.Unmarshal([]byte(`{"schema":"wendy.g1-site-pose.v1","connected":true,"site_id":"site","model_revision":"rev","model_sha256":"sha","placement":"placed","pose":{"x":1,"y":2,"yaw_rad":0},"walk_alignment":true,"odom_epoch":"epoch","confidence":{"best":0.6,"runner_up":0.2}}`), &p)
	return p, g1MapperState{X: 1, Y: 2, Epoch: "epoch", Mode: "idle", Calibrated: true}
}
func TestG1ReadinessAndFrameConversion(t *testing.T) {
	p, m := g1StateFixture()
	if err := g1Readiness(p, m, "site", "rev", "sha", true); err != nil {
		t.Fatal(err)
	}
	m.Yaw = math.Pi / 2
	target := g1Odom(p, m, [2]float64{2, 2})
	if math.Hypot(target[0]-1, target[1]-3) > 1e-8 {
		t.Fatal(target)
	}
	for _, fault := range []string{"epoch", "weak", "ambiguous", "stale", "held", "busy", "saved", "uncalibrated", "identity"} {
		t.Run(fault, func(t *testing.T) {
			p, m := g1StateFixture()
			switch fault {
			case "held":
				p.Held = true
			case "epoch":
				m.Epoch = "new"
			case "weak":
				p.Confidence.Best = .1
			case "ambiguous":
				p.Confidence.RunnerUp = .55
			case "stale":
				p.Connected = false
			case "busy":
				m.Mode = "walking"
			case "saved":
				m.Map = json.RawMessage(`"saved"`)
			case "uncalibrated":
				m.Calibrated = false
			case "identity":
				p.Revision = "new"
			}
			if err := g1Readiness(p, m, "site", "rev", "sha", true); err == nil {
				t.Fatal("unsafe pose accepted")
			}
		})
	}
}
func TestG1DoorwayLineUpAndRefusal(t *testing.T) {
	door := g1Door{Name: "Door", A: [2]float64{0, -.5}, B: [2]float64{0, .5}, State: "open"}
	legs, err := g1DoorLegs([2]float64{-2, 0}, [2]float64{2, 0}, []g1Door{door})
	if err != nil || len(legs) != 3 || legs[0].Goal[0] != -.7 || legs[1].Goal[0] != .8 || legs[1].Door != "Door" || legs[2].Goal[0] != 2 {
		t.Fatal(legs, err)
	}
	for _, state := range []string{"closed", "unknown"} {
		door.State = state
		if _, err = g1DoorLegs([2]float64{-2, 0}, [2]float64{2, 0}, []g1Door{door}); err == nil {
			t.Fatal("unverified door allowed")
		}
	}
}
func TestG1SupervisionExpiryStopsAndReplayDoesNotMove(t *testing.T) {
	var mu sync.Mutex
	goCount, stopCount, beats := 0, 0, 0
	p, m := g1StateFixture()
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/pose":
			json.NewEncoder(w).Encode(p)
		case "/state":
			json.NewEncoder(w).Encode(m)
		case "/doors":
			w.Write([]byte(`{"doors":[]}`))
		case "/go":
			goCount++
			m.Mode = "walking"
			close(entered)
			w.Write([]byte(`{"accepted":true}`))
		case "/heartbeat":
			beats++
			w.Write([]byte(`{}`))
		case "/stop":
			stopCount++
			m.Mode = "idle"
			w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, err := NewG1Controller(G1Config{PoseURL: server.URL + "/pose", MapperURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	task := robotTask{Destination: "Kitchen"}
	if _, err = c.start(context.Background(), "request-one", "site/rev", "sha", "walk", "current", "left", [2]float64{4, 2}, task); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("did not start")
	}
	c.mu.Lock()
	run := c.active
	run.lease = time.Now().Add(-time.Second)
	c.mu.Unlock()
	c.operation("request-one", "renew")
	select {
	case <-run.done:
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop")
	}
	out, err := c.start(context.Background(), "request-one", "site/rev", "sha", "walk", "current", "left", [2]float64{4, 2}, task)
	if err != nil || out.State != "canceled" {
		t.Fatal(out, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if goCount != 1 || stopCount != 1 || beats != 0 {
		t.Fatal(goCount, stopCount, beats)
	}
}
func TestG1RejectsInsecureDoorwayAndRedirects(t *testing.T) {
	if _, err := NewG1Controller(G1Config{PoseURL: "http://localhost/pose", MapperURL: "http://localhost", DoorwayURL: "http://localhost"}); err == nil {
		t.Fatal("insecure doorway accepted")
	}
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer source.Close()
	c, _ := NewG1Controller(G1Config{PoseURL: source.URL, MapperURL: source.URL})
	if err := c.call(context.Background(), "pose", "", nil, nil); err == nil || redirected {
		t.Fatal("followed redirect", err)
	}
}

func TestG1FetchHandoffDoesNotClaimCompletionOrStopPickup(t *testing.T) {
	for _, outcome := range []struct {
		reason, state string
		stops         int
	}{
		{"pickup_started", "handed_off", 0},
		{"picked_up", "completed", 1},
		{"arrived", "failed", 1},
	} {
		t.Run(outcome.reason, func(t *testing.T) {
			p, m := g1StateFixture()
			var mu sync.Mutex
			fetches, stops, beats := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/pose":
					json.NewEncoder(w).Encode(p)
				case "/state":
					json.NewEncoder(w).Encode(m)
				case "/doors":
					w.Write([]byte(`{"doors":[]}`))
				case "/fetch":
					fetches++
					m.HaltReason = outcome.reason
					w.Write([]byte(`{"accepted":true}`))
				case "/stop":
					stops++
					w.Write([]byte(`{}`))
				case "/heartbeat":
					beats++
					w.Write([]byte(`{}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			c, err := NewG1Controller(G1Config{PoseURL: server.URL + "/pose", MapperURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			task := robotTask{Destination: "Kitchen"}
			start := func() (robotTaskStatus, error) {
				return c.start(context.Background(), "fetch-once", "site/rev", "sha", "fetch", "current", "left", [2]float64{4, 2}, task)
			}
			if _, err = start(); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			run := c.active
			c.mu.Unlock()
			select {
			case <-run.done:
			case <-time.After(2 * time.Second):
				t.Fatal("fetch did not end")
			}
			for _, op := range []string{"status", "renew", "stop"} {
				status, err := c.operation("fetch-once", op)
				if err != nil || status.State != outcome.state {
					t.Fatal(op, status, err)
				}
			}
			if status, err := start(); err != nil || status.State != outcome.state {
				t.Fatal("replay changed result", status, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if fetches != 1 || stops != outcome.stops || beats != 0 {
				t.Fatal("unexpected commands after fetch", fetches, stops, beats)
			}
		})
	}
}
