package agentmodule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/appservice"
	"github.com/wendylabsinc/wendy/go/world/production/meshtransport"
	"github.com/wendylabsinc/wendy/go/world/production/proofref"
	"github.com/wendylabsinc/wendy/go/world/production/replication"
	"github.com/wendylabsinc/wendy/go/world/production/robotinteraction"
	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
	"github.com/wendylabsinc/wendy/go/world/production/serviceaccess"
	"github.com/wendylabsinc/wendy/go/world/production/serviceevidence"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialcapture"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
	"google.golang.org/grpc"
)

// Test-only adapter for macOS: Query reads the production current local/remote
// stores and final authority filters. Signature verification still happens in
// robotspatial. This does NOT simulate Linux process/socket attribution and is
// never built into a command or installed agent.
type peerFixtureReader struct {
	appv1.WorldAppServiceClient
	f     *moduleReplicaFixture
	scope serviceorigin.Scope
}

func (c peerFixtureReader) Clock(ctx context.Context, q *appv1.ClockRequest, _ ...grpc.CallOption) (*appv1.ClockReply, error) {
	w, e := c.f.m.physicalNow()
	if e != nil {
		return nil, e
	}
	s := c.scope
	r := &appv1.ClockReply{Nonce: bytes.Clone(q.Nonce), Physical: &appv1.PhysicalClock{EarliestUnixNs: w.Earliest.UnixNano(), LatestUnixNs: w.Latest.UnixNano(), BootId: w.BootID, MonotonicNs: int64(w.Monotonic), Source: w.Source}, SampleClockDomain: c.f.config.Policy.SampleClockDomain, SampleUnixNs: c.f.m.sampleNow(ctx).UnixNano(), Tenant: s.Tenant, Site: s.Site, Device: s.Device, App: s.App, Service: s.Service, ExecutionDomain: s.ExecutionDomain, DeploymentGeneration: s.DeploymentGeneration, ServerBootId: c.f.m.clockIncarnation}
	if !c.f.m.clockResponseCurrent(s, r) {
		return nil, ErrDenied
	}
	return r, nil
}
func (c peerFixtureReader) PhysicalClock(ctx context.Context, q *appv1.ClockRequest, _ ...grpc.CallOption) (*appv1.PhysicalClockReply, error) {
	w, e := c.f.m.physicalNow()
	if e != nil {
		return nil, e
	}
	s := c.scope
	r := &appv1.PhysicalClockReply{Nonce: bytes.Clone(q.Nonce), Physical: &appv1.PhysicalClock{EarliestUnixNs: w.Earliest.UnixNano(), LatestUnixNs: w.Latest.UnixNano(), BootId: w.BootID, MonotonicNs: int64(w.Monotonic), Source: w.Source}, Tenant: s.Tenant, Site: s.Site, Device: s.Device, App: s.App, Service: s.Service, ExecutionDomain: s.ExecutionDomain, DeploymentGeneration: s.DeploymentGeneration, ServerBootId: c.f.m.clockIncarnation}
	if !c.f.m.physicalClockResponseCurrent(s, r) {
		return nil, ErrDenied
	}
	return r, nil
}
func (c peerFixtureReader) Query(ctx context.Context, q *appv1.QueryRequest, _ ...grpc.CallOption) (*appv1.QueryReply, error) {
	if q == nil || len(q.Sources) != 1 || q.After != "" || q.Limit != serviceaccess.MaxQueryRecords {
		return nil, ErrDenied
	}
	want := q.Sources[0]
	source := serviceaccess.Source{Device: want.Device, App: want.App, Service: want.Service, ComponentType: want.ComponentType, Stream: want.Stream}
	c.f.m.mu.RLock()
	b := c.f.m.bindings[bindingKey(c.scope.App, c.scope.Service)]
	allowed := b != nil && subscribed(b, source)
	c.f.m.mu.RUnlock()
	if !allowed {
		return nil, ErrDenied
	}
	var proofs []serviceorigin.SignedRecord
	if source.Device == c.scope.Device {
		var e error
		proofs, e = c.f.m.journal.SnapshotSelected(ctx, []proofref.Source{{Tenant: c.scope.Tenant, Site: c.scope.Site, Device: source.Device, App: source.App, Service: source.Service, Component: source.ComponentType, Stream: source.Stream}})
		if e != nil {
			return nil, e
		}
	} else {
		peer, exists := c.f.m.replica.peers[source.Device]
		if !exists {
			return nil, ErrDenied
		}
		values, e := peer.store.Snapshot(ctx)
		if e != nil {
			return nil, e
		}
		for _, v := range values {
			var p serviceorigin.SignedRecord
			if json.Unmarshal(v.Envelope, &p) != nil {
				return nil, ErrDenied
			}
			proofs = append(proofs, p)
		}
	}
	selected := proofs[:0]
	for _, p := range proofs {
		var r serviceorigin.Record
		if json.Unmarshal(p.Record, &r) != nil {
			return nil, ErrDenied
		}
		if r.Scope.Device == source.Device && r.Scope.App == source.App && r.Scope.Service == source.Service && r.Publication.Stream == source.Stream && r.Publication.ComponentType == source.ComponentType {
			selected = append(selected, p)
		}
	}
	proofs, e := c.f.m.filterQueryCurrent(ctx, selected, c.scope)
	if e != nil {
		return nil, e
	}
	out := &appv1.QueryReply{}
	for _, p := range proofs {
		var r serviceorigin.Record
		if json.Unmarshal(p.Record, &r) != nil {
			return nil, ErrDenied
		}
		if r.Scope.Device == source.Device && r.Scope.App == source.App && r.Scope.Service == source.Service && r.Publication.Stream == source.Stream && r.Publication.ComponentType == source.ComponentType {
			raw, e := json.Marshal(p)
			if e != nil {
				return nil, e
			}
			out.SignedRecordJson = append(out.SignedRecordJson, raw)
		}
	}
	return out, nil
}

var peerFixtureHTTP = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return ErrDenied }}

func peerSimHTTP(base, token, path string, body any) ([]byte, error) {
	method := http.MethodGet
	var data []byte
	var e error
	if body != nil {
		method = http.MethodPost
		data, e = json.Marshal(body)
		if e != nil {
			return nil, e
		}
	}
	req, e := http.NewRequest(method, base+path, bytes.NewReader(data))
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	r, e := peerFixtureHTTP.Do(req)
	if e != nil {
		return nil, e
	}
	defer r.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(r.Body, spatialcapture.MaxSourceBytes+1))
	if e != nil || len(raw) > spatialcapture.MaxSourceBytes {
		return nil, ErrDenied
	}
	if r.StatusCode == 409 {
		var refusal struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &refusal) == nil && refusal.Code == "peer_position_unavailable" {
			return raw, robotspatial.ErrUnavailable
		}
	}
	if r.StatusCode != 200 && r.StatusCode != 202 {
		return raw, fmt.Errorf("%s: HTTP %d: %s", path, r.StatusCode, string(raw))
	}
	return raw, nil
}

func publishPeerCapture(f *moduleReplicaFixture, publisher appservice.Publisher, connection replication.Connection, c spatialcapture.Capture, seen map[string]bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	source := serviceaccess.Source{Device: f.cert.Principal, App: "com.example.replica", Service: "sensor", ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
	for _, ref := range c.Observation.Evidence {
		if seen[ref.SHA256] {
			continue
		}
		data := c.Evidence[ref.SHA256]
		until := time.Now().Add(5 * time.Minute).UnixMilli()
		for offset := 0; offset < len(data); offset += serviceevidence.MaxChunk {
			end := min(offset+serviceevidence.MaxChunk, len(data))
			_, err := f.m.evidence.Put(ctx, f.m.owner(source), serviceevidence.PutRequest{SHA256: ref.SHA256, Size: ref.Size, Offset: int64(offset), Data: data[offset:end], ContentType: ref.MediaType, RetainUntilUnixMS: until})
			if err != nil {
				return err
			}
		}
		seen[ref.SHA256] = true
	}
	proof, err := publisher.Publish(ctx, c.Publication)
	if err != nil {
		return err
	}
	if err = f.identity.WithCurrent(1, func() error { return f.m.admitArchived(ctx, proof) }); err != nil {
		return err
	}
	f.m.offerReplicaLatest(proof)
	items, err := f.m.TakeReplicaLatest(ctx, f.peer.cert.Principal)
	if err != nil {
		return err
	}
	result, err := f.m.SendReplicaLatest(ctx, f.peer.cert.Principal, connection, items)
	if err != nil {
		return err
	}
	if !result.Complete {
		return ErrDenied
	}
	return nil
}

// Explicit opt-in local physics experiment. Each Go2 publishes from a distinct
// signed device identity, the other reads its received replica, and only those
// re-verified estimates are relayed to the measured-sensor controller. No scene
// or truth endpoint is read for planning. Setup/reset/Stop target loopback only.
func TestLivePeerAwarenessOverAuthenticatedWendyNet(t *testing.T) {
	t.Cleanup(peerFixtureHTTP.CloseIdleConnections)
	base := os.Getenv("WENDY_PEER_SIM_URL")
	if base == "" {
		t.Skip("explicit WENDY_PEER_SIM_URL local simulator required")
	}
	u, e := url.Parse(base)
	if e != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("loopback simulator origin required")
	}
	token := os.Getenv("PEER_BRIDGE_TOKEN")
	out := os.Getenv("WENDY_PEER_REPORT_DIR")
	if token == "" || !filepath.IsAbs(out) {
		t.Fatal("bridge token and absolute artifact directory required")
	}
	if e = os.MkdirAll(out, 0700); e != nil {
		t.Fatal(e)
	}
	call := func(path string, body any) []byte {
		raw, e := peerSimHTTP(base, token, path, body)
		if e != nil {
			t.Fatal(e)
		}
		return raw
	}
	defer func() { _, _ = peerSimHTTP(base, token, "/api/stop", map[string]any{}) }()
	call("/api/reset", map[string]any{})
	start := call("/api/start", map[string]any{})
	var started struct {
		Generation string `json:"generation"`
	}
	if json.Unmarshal(start, &started) != nil || started.Generation == "" {
		t.Fatalf("start response: %s", start)
	}
	helpRequestID := "peer-help-" + started.Generation
	bp := call("/api/map", nil)
	blueprint, e := spatialcapture.BlueprintID(bp)
	if e != nil {
		t.Fatal("blueprint:", e)
	}
	var header struct {
		Run          string `json:"run_id"`
		Epoch        uint64 `json:"epoch"`
		Anchor       int64  `json:"simulation_anchor_unix_ns"`
		SimulationNS int64  `json:"simulation_ns"`
	}
	initial := call("/api/sensors", nil)
	if json.Unmarshal(initial, &header) != nil || header.Run == "" || header.Epoch == 0 || header.Anchor <= 0 {
		t.Fatalf("source metadata: %s", initial)
	}
	captureCfg := spatialcapture.Config{RunID: header.Run, Epoch: header.Epoch, SimulationAnchorUnixNS: header.Anchor, ScenarioVersion: "peer-awareness-v1", Frame: world.FrameRef{ID: "courtyard-enu", Revision: blueprint}, Stream: "spatial", PlanarRobots: []string{"scout", "inspector"}, ClockErrorBound: time.Millisecond, GroundHeightM: .3, GroundHeightVarianceM2: .04, GroundTiltVarianceRad2: .01, SightingHeightVarianceM2: .04}
	var sample atomic.Int64
	advanceSample := func(value int64) {
		for {
			prior := sample.Load()
			if prior >= value {
				return
			}
			if sample.CompareAndSwap(prior, value) {
				return
			}
		}
	}
	advanceSample(header.Anchor + header.SimulationNS + int64(2*time.Millisecond))
	// Observe the source clock independently of publication/query latency.
	clockCtx, stopClock := context.WithCancel(context.Background())
	t.Cleanup(stopClock)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-clockCtx.Done():
				return
			case <-ticker.C:
			}
			raw, err := peerSimHTTP(base, token, "/api/sensors", nil)
			var current struct {
				Run          string `json:"run_id"`
				Epoch        uint64 `json:"epoch"`
				Anchor       int64  `json:"simulation_anchor_unix_ns"`
				SimulationNS int64  `json:"simulation_ns"`
			}
			if err != nil || json.Unmarshal(raw, &current) != nil {
				sample.Store(0)
				continue
			}
			if current.Run != header.Run || current.Epoch != header.Epoch || current.Anchor != header.Anchor {
				sample.Store(0)
				return
			}
			advanceSample(current.Anchor + current.SimulationNS + int64(2*time.Millisecond))
		}
	}()

	pair, hosts := newMeshReplicaPair(t, spatialrecord.ComponentType, meshFixtureOptions{Policy: func(p *Policy) {
		p.SampleClockDomain = spatialrecord.ClockDomain(header.Run)
		p.Frames = []world.FrameRef{captureCfg.Frame}
	}, Clock: liveMeshFixtureClock{start: time.Now()}, SampleNow: func() time.Time {
		value := sample.Load()
		if value == 0 {
			return time.Time{}
		}
		return time.Unix(0, value)
	}})
	closeLink, e := meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if e != nil {
		t.Fatal(e)
	}
	defer closeLink()
	var connections [2]replication.Connection
	for i := range pair {
		deadline := time.Now().Add(25 * time.Second)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			connections[i], e = hosts[i].Dial(ctx, pair[1-i].cert.Principal)
			cancel()
			if e == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(e)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Cleanup(func() { _ = connections[i].Close.Close() })
	}
	var publishers [2]appservice.Publisher
	var sessions [2]*robotspatial.Session
	ids := []string{"scout", "inspector"}
	robots := []robotspatial.CommissionedRobot{}
	for i, id := range ids {
		robots = append(robots, robotspatial.CommissionedRobot{RobotID: id, Source: robotspatial.Source{Device: pair[i].cert.Principal, App: "com.example.replica", Service: "sensor", Stream: "spatial"}})
	}
	for i, f := range pair {
		publishers[i] = f.publisher(t, 0, 1)
		_ = f.publisher(t, 1, 1)
		scope := f.config.Policy.scope(f.config.Policy.Grants[1], 1)
		cfg := robotspatial.Config{Tenant: scope.Tenant, Site: scope.Site, Device: scope.Device, App: scope.App, Service: scope.Service, ExpectedGeneration: 1, RootsDER: f.config.Roots, RunID: header.Run, SimulationEpoch: header.Epoch, SimulationAnchorUnixNS: header.Anchor, Frame: captureCfg.Frame, BlueprintSHA256: blueprint, Robots: robots, RequestTimeoutMS: 3000}
		sessions[i], e = robotspatial.New(cfg, peerFixtureReader{f: f, scope: scope})
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = sessions[i].Close() })
	}
	seenEvidence := [2]map[string]bool{{}, {}}
	previous := int64(-1)
	updates := 0
	taskStarted := false
	completed := false
	var first, last robotspatial.Pair
	var interaction *robotinteraction.Manager
	var interactionState, handoffState robotinteraction.State
	var taskResponse json.RawMessage
	var taskID string
	nextLeaseRefresh := time.Now().Add(10 * time.Second)
	deadline := time.Now().Add(110 * time.Second)
	for time.Now().Before(deadline) {
		if time.Now().After(nextLeaseRefresh) {
			refreshed := make(chan error, 2)
			for _, f := range pair {
				go func() { refreshed <- f.m.RefreshReplication(context.Background()) }()
			}
			var failure error
			for range pair {
				if e := <-refreshed; e != nil {
					failure = e
				}
			}
			if failure != nil {
				t.Fatal("source authority refresh:", failure)
			}
			nextLeaseRefresh = time.Now().Add(10 * time.Second)
		}
		raw := call("/api/sensors", nil)
		ready, e := spatialcapture.SourceReady(raw, bp, captureCfg)
		if e != nil {
			t.Fatal(e)
		}
		if !ready {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		captures, e := spatialcapture.Convert(raw, bp, captureCfg)
		if e != nil {
			t.Fatal(e)
		}
		if len(captures) != 2 || captures[0].Observation.SimulationNS <= previous {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		captureWall := time.Unix(0, captures[0].Observation.CapturedUnixNS)
		if time.Since(captureWall) > 250*time.Millisecond {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		startedBatch := time.Now()
		previous = captures[0].Observation.SimulationNS
		advanceSample(header.Anchor + previous + int64(2*time.Millisecond))
		delivered := make(chan error, 2)
		for _, capture := range captures {
			i := 0
			if capture.Observation.RobotID == "inspector" {
				i = 1
			}
			go func() {
				delivered <- publishPeerCapture(pair[i], publishers[i], connections[i], capture, seenEvidence[i])
			}()
		}
		var deliveryError error
		for range captures {
			if err := <-delivered; err != nil {
				deliveryError = err
			}
		}
		if deliveryError != nil {
			t.Fatal("signed peer delivery:", deliveryError)
		}

		t.Logf("batch publication+delivery %s; acquisition age %s", time.Since(startedBatch), time.Since(captureWall))
		// Each independently queries the other through its own received replica.
		type peerRead struct {
			index int
			pair  robotspatial.Pair
			err   error
		}
		reads := make(chan peerRead, 2)
		readCount := 0
		for i, s := range sessions {
			if updates > 0 && i == 0 {
				continue
			}
			readCount++
			go func() {
				got, e := s.QueryPair(context.Background(), "scout", "inspector")
				reads <- peerRead{i, got, e}
			}()
		}
		for range readCount {
			r := <-reads
			if r.err != nil {
				t.Fatalf("reader %d: %v", r.index, r.err)
			}
			if r.index == 1 {
				last = r.pair
			}
		}

		updates++
		if updates == 1 {
			first = last
			// Both peers queried independently. Start control on the next fresh batch.
			continue
		}
		t.Logf("batch peer queries %s; acquisition age %s", time.Since(startedBatch), time.Since(captureWall))
		_, relayErr := peerSimHTTP(base, token, "/api/peers", map[string]any{"task_generation": started.Generation, "pair": last})
		if errors.Is(relayErr, robotspatial.ErrUnavailable) {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if relayErr != nil {
			t.Fatal(relayErr)
		}
		if interaction == nil {
			interaction, e = robotinteraction.New(robotinteraction.Config{Generation: started.Generation, ExpiresAt: last.Clock.PhysicalLatest.Add(120 * time.Second), Robots: []robotinteraction.RobotCapabilities{{RobotID: "scout", Navigate: true, HelpSkills: []string{"rendezvous"}, BodyRadiusM: .4}, {RobotID: "inspector", Navigate: true, HelpSkills: []string{"rendezvous"}, BodyRadiusM: .4}}, Positions: sessions[1], Clock: sessions[1].ReadClock})
			if e != nil {
				t.Fatal(e)
			}
			t.Cleanup(interaction.Stop)
			request := robotinteraction.Request{Version: 1, ID: helpRequestID, FromID: "scout", ToID: "inspector", Kind: robotinteraction.Help, HelpSkill: "rendezvous", Generation: started.Generation, IssuedUnixNS: last.Clock.PhysicalEarliest.Add(-time.Millisecond).UnixNano(), ExpiresUnixNS: last.Clock.PhysicalLatest.Add(90 * time.Second).UnixNano(), MaxTravelM: 8, StandoffM: 1.05}
			if _, e = interaction.Offer(context.Background(), "scout", request); e != nil {
				t.Fatal(e)
			}
			if _, e = interaction.Accept(context.Background(), "inspector", request.ID); e != nil {
				t.Fatal(e)
			}
			interactionState, e = interaction.Plan(context.Background(), "inspector", request.ID)
			if e != nil || interactionState.Goal == nil {
				t.Fatal("help plan:", e)
			}
			handoff := request
			handoff.ID = "handoff-" + started.Generation
			handoff.Kind = robotinteraction.Handoff
			handoff.HelpSkill = ""
			handoff.ObjectID = "sample-item"
			handoff.ObjectMassKG = .1
			handoffState, e = interaction.Offer(context.Background(), "scout", handoff)
			if e != nil || handoffState.Phase != robotinteraction.Rejected {
				t.Fatal("Go2 handoff not rejected", e)
			}
			// Refresh the received pose before dispatch; planning does not renew it.
			continue
		} else if !taskStarted {
			if !time.Now().Before(interactionState.Goal.PhysicalValidUntil) {
				t.Fatal("initial plan expired before dispatch")
			}
			taskResponse = call("/api/robots/inspector/task", map[string]any{"action": "approach_peer", "peer": "scout", "generation": started.Generation, "request_id": helpRequestID, "timeout": 90, "max_travel_m": interactionState.Goal.RemainingTravelM, "standoff_m": interactionState.Goal.StandoffM})
			var task struct {
				ID string `json:"task_id"`
			}
			if json.Unmarshal(taskResponse, &task) != nil || task.ID == "" {
				t.Fatalf("bad task reply: %s", taskResponse)
			}
			taskID = task.ID
			taskStarted = true
		} else {
			interactionState, e = interaction.Plan(context.Background(), "inspector", helpRequestID)
			if e != nil {
				t.Fatal("help replan:", e)
			}
		}

		// Read-only task state is a controller report, never item-transfer proof.
		state := call("/api/robots/inspector/task/"+taskID, nil)
		var status struct {
			State    string  `json:"state"`
			Distance float64 `json:"distance_m"`
			Standoff float64 `json:"effective_standoff_m"`
			Result   struct {
				Arrived         bool    `json:"arrived"`
				HelpCompleted   bool    `json:"help_completed"`
				ItemTransferred bool    `json:"item_transferred"`
				Distance        float64 `json:"distance_m"`
			} `json:"result"`
		}
		if json.Unmarshal(state, &status) != nil {
			t.Fatal("bad task status")
		}
		if status.State == "succeeded" {
			if updates < 2 || !status.Result.Arrived || status.Result.HelpCompleted || status.Result.ItemTransferred || math.IsNaN(status.Distance) || status.Distance < status.Standoff-.3 || status.Distance > status.Standoff+.23 || math.Abs(status.Distance-status.Result.Distance) > 1e-8 {
				t.Fatalf("inconsistent measured rendezvous: %s", state)
			}
			completed = true
			taskResponse = state
			break
		}
		if status.State == "failed" || status.State == "cancelled" {
			t.Fatalf("approach failed: %s", state)
		}

		time.Sleep(25 * time.Millisecond)
	}
	report := map[string]any{"passed": completed, "help_protocol": interactionState, "handoff_refusal": handoffState, "updates_each_direction": updates, "first_pair": first, "last_pair": last, "controller_report": taskResponse, "item_transferred": false, "physical_help_completed": false, "transport": "two signed device sources; TLS1.3 WendyNet carrier; Babel routed gVisor IPv6; mutually authenticated WorldReplicaService", "local_app_access": "test-only macOS adapter; Linux Unix peer attribution not exercised", "clock_authority": "explicit local test fixture", "public_roots_der": pair[0].config.Roots, "temporary_journal_root": os.TempDir()}
	encoded, _ := json.MarshalIndent(report, "", "  ")
	if e = os.WriteFile(filepath.Join(out, "report.json"), encoded, 0600); e != nil {
		t.Fatal(e)
	}
	if !completed {
		t.Fatalf("no measured rendezvous before deadline; %d updates", updates)
	}
	t.Logf("measured peer rendezvous complete; %d signed updates each direction; report %s", updates, filepath.Join(out, "report.json"))
}
