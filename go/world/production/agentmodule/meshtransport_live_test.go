package agentmodule

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/meshtransport"
	"github.com/wendylabsinc/wendy/go/world/production/replication"
	"github.com/wendylabsinc/wendy/go/world/production/serviceaccess"
	"github.com/wendylabsinc/wendy/go/world/production/serviceevidence"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialcapture"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
	"github.com/wendylabsinc/wendy/go/world/production/trustedtime"
)

// This clock is explicitly local fixture commissioning, not a production World
// clock authority. Sample acquisition remains the unmodified simulator clock.
type liveMeshFixtureClock struct{ start time.Time }

func (c liveMeshFixtureClock) Now() (trustedtime.Interval, error) {
	now := time.Now()
	return trustedtime.Interval{Earliest: now.Add(-time.Millisecond), Latest: now.Add(time.Millisecond), BootID: "live-mesh-test-only", Monotonic: time.Since(c.start) + time.Second, Domain: "physical", Authenticated: true, Source: "explicit-local-test-wall-anchor"}, nil
}

func liveSensorGet(t *testing.T, base, path string) []byte {
	t.Helper()
	client := http.Client{Timeout: 3 * time.Second}
	r, err := client.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("sensor HTTP %d", r.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, spatialcapture.MaxSourceBytes+1))
	if err != nil || len(raw) > spatialcapture.MaxSourceBytes {
		t.Fatal("sensor payload unavailable/oversized", err)
	}
	return raw
}

// Explicit opt-in; this never starts a mission, drives a robot, or reads /state
// or /scene truth. It sends a fresh captured batch over two real Wendy Net nodes.
func TestLiveSensorSnapshotOverAuthenticatedWendyNet(t *testing.T) {
	base := os.Getenv("WENDY_MESH_SENSOR_URL")
	if base == "" {
		t.Skip("set WENDY_MESH_SENSOR_URL to explicit loopback sensor API")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" {
		t.Fatal("explicit loopback HTTP origin required")
	}
	host := parsed.Hostname()
	if host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback()) {
		t.Fatal("only loopback simulator APIs permitted")
	}
	output := os.Getenv("WENDY_MESH_REPORT_DIR")
	if output == "" || !filepath.IsAbs(output) {
		t.Fatal("absolute WENDY_MESH_REPORT_DIR required; keep artifacts outside repo")
	}
	if err = os.MkdirAll(output, 0700); err != nil {
		t.Fatal(err)
	}
	batchCount := 1
	if value := os.Getenv("WENDY_MESH_BATCHES"); value != "" {
		batchCount, err = strconv.Atoi(value)
		if err != nil || batchCount < 1 || batchCount > 5 {
			t.Fatal("WENDY_MESH_BATCHES must be 1..5")
		}
	}
	rootOutput := output
	var receipts []map[string]any
	var previousSimulationNS, previousHostNS int64 = -1, -1
	originals := map[string][]byte{}
	retainedEvidence := map[string]serviceevidence.Reference{}
	blueprint := liveSensorGet(t, base, "/api/map")
	blueprintID, err := spatialcapture.BlueprintID(blueprint)
	if err != nil {
		t.Fatal(err)
	}
	initial := liveSensorGet(t, base, "/api/sensors")
	var metadata struct {
		RunID        string `json:"run_id"`
		Anchor       int64  `json:"simulation_anchor_unix_ns"`
		Epoch        uint64 `json:"epoch"`
		SimulationNS int64  `json:"simulation_ns"`
		Poses        map[string]struct {
			Input string `json:"input_record_id"`
		} `json:"poses"`
		Observations map[string]struct {
			Stamp struct {
				Host         int64  `json:"host_unix_ns"`
				SimulationNS int64  `json:"simulation_ns"`
				Epoch        uint64 `json:"epoch"`
			} `json:"stamp"`
		} `json:"observations"`
	}
	if err = json.Unmarshal(initial, &metadata); err != nil {
		t.Fatal(err)
	}
	run := metadata.RunID
	if run == "" || run == "volatile" || metadata.Anchor <= 0 {
		t.Fatal("durable source run identity required")
	}
	captured := int64(0)
	for _, observation := range metadata.Observations {
		if observation.Stamp.Epoch == metadata.Epoch && observation.Stamp.SimulationNS == metadata.SimulationNS {
			captured = observation.Stamp.Host
			break
		}
	}
	if captured <= 0 {
		t.Fatal("original camera acquisition timestamp unavailable")
	}
	cfg := spatialcapture.Config{RunID: run, ScenarioVersion: "live-api", Epoch: metadata.Epoch, SimulationAnchorUnixNS: metadata.Anchor, Frame: world.FrameRef{ID: "courtyard-enu", Revision: blueprintID}, Stream: "spatial", ClockErrorBound: time.Millisecond, GroundHeightM: .3, GroundHeightVarianceM2: .04, GroundTiltVarianceRad2: .01, SightingHeightVarianceM2: .04}
	var sample atomic.Int64
	sample.Store(metadata.Anchor + metadata.SimulationNS + int64(2*time.Millisecond))
	clock := liveMeshFixtureClock{start: time.Now()}
	pair, hosts := newMeshReplicaPair(t, spatialrecord.ComponentType, meshFixtureOptions{Policy: func(p *Policy) {
		p.SampleClockDomain = spatialrecord.ClockDomain(run)
		p.Frames = []world.FrameRef{cfg.Frame}
	}, Clock: clock, SampleNow: func() time.Time { return time.Unix(0, sample.Load()) }})
	link, err := meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	defer link()
	// Establish routing/authentication before acquiring the short-lived payload.
	var liveConnection replication.Connection
	deadline := time.Now().Add(25 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		connection, e := hosts[0].Dial(ctx, pair[1].cert.Principal)
		cancel()
		if e == nil {
			liveConnection = connection
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mesh route unavailable", e)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer liveConnection.Close.Close()
	publisher := pair[0].publisher(t, 0, 1)
	_ = pair[1].publisher(t, 1, 1)
	for batch := 1; batch <= batchCount; batch++ {
		output = rootOutput
		if batchCount > 1 {
			output = filepath.Join(rootOutput, fmt.Sprintf("batch-%02d", batch))
			if err := os.MkdirAll(output, 0700); err != nil {
				t.Fatal(err)
			}
		}
		var captures []spatialcapture.Capture
		var raw []byte
		requireSighting := os.Getenv("WENDY_MESH_REQUIRE_SIGHTING") == "1" && batch == 1
		deadline = time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			raw = liveSensorGet(t, base, "/api/sensors")
			captures, err = spatialcapture.Convert(raw, blueprint, cfg)
			if batchCount > 1 && !requireSighting {
				poses := captures[:0]
				for _, capture := range captures {
					if capture.Observation.Kind == "pose" {
						poses = append(poses, capture)
					}
				}
				captures = poses
			}
			hasSighting := false
			for _, capture := range captures {
				hasSighting = hasSighting || capture.Observation.Kind == "sighting"
			}
			if err == nil && len(captures) > 0 && captures[0].Observation.SimulationNS > previousSimulationNS && captures[0].Observation.CapturedUnixNS > previousHostNS && (!requireSighting || hasSighting) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil || len(captures) == 0 {
			t.Fatal("fresh source conversion refused", err)
		}
		if requireSighting {
			found := false
			for _, capture := range captures {
				found = found || capture.Observation.Kind == "sighting"
			}
			if !found {
				t.Fatal("no fresh camera sighting before deadline")
			}
		}
		if captures[0].Observation.SimulationNS <= previousSimulationNS || captures[0].Observation.CapturedUnixNS <= previousHostNS {
			t.Fatal("no newer original acquisition before deadline")
		}
		previousSimulationNS, previousHostNS = captures[0].Observation.SimulationNS, captures[0].Observation.CapturedUnixNS
		sample.Store(captures[0].Observation.SampleTime().Add(2 * time.Millisecond).UnixNano())
		if err := os.WriteFile(filepath.Join(output, "source-before-publication.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		t.Logf("batch %d acquisition age at publication: %s", batch, time.Since(time.Unix(0, previousHostNS)))
		source := serviceaccess.Source{Device: pair[0].cert.Principal, App: "com.example.replica", Service: "sensor", ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
		uploaded := map[string]serviceevidence.Reference{}
		evidenceBytes := map[string][]byte{}
		for _, capture := range captures {
			for _, ref := range capture.Observation.Evidence {
				data, ok := capture.Evidence[ref.SHA256]
				sum := sha256.Sum256(data)
				if !ok || hex.EncodeToString(sum[:]) != ref.SHA256 || int64(len(data)) != ref.Size || ref.MediaType != "application/json" {
					t.Fatal("capture evidence missing or inconsistent")
				}
				if _, done := uploaded[ref.SHA256]; !done {
					stored, exists := retainedEvidence[ref.SHA256]
					if !exists {
						stored = putMedia(t, pair[0], source, data, ref.MediaType, time.Now().Add(time.Minute).UnixMilli())
						retainedEvidence[ref.SHA256] = stored
					}
					uploaded[ref.SHA256] = stored
					evidenceBytes[ref.SHA256] = data
				}
			}
		}
		signedOriginals := map[string]serviceorigin.SignedRecord{}
		for _, capture := range captures {
			proof := pair[0].publish(t, publisher, capture.Publication)
			originals[capture.Publication.Entity] = proof.Record
			signedOriginals[capture.Publication.Entity] = proof
			pair[0].m.offerReplicaLatest(proof)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		deliveredRecords := 0
		for drain := 0; drain <= len(captures); drain++ {
			items, takeErr := pair[0].m.TakeReplicaLatest(ctx, pair[1].cert.Principal)
			if takeErr != nil {
				cancel()
				t.Fatal("fresh latest queue", takeErr)
			}
			if len(items) == 0 {
				break
			}
			for _, item := range items {
				if item.Entry.Kind == replication.Record {
					deliveredRecords++
				}
			}
			result, sendErr := pair[0].m.SendReplicaLatest(ctx, pair[1].cert.Principal, liveConnection, items)
			if sendErr != nil || !result.Complete {
				cancel()
				t.Fatalf("authenticated latest delivery: %+v %v", result, sendErr)
			}
			if deliveredRecords == len(captures) {
				break
			}
		}
		cancel()
		if deliveredRecords != len(captures) {
			t.Fatalf("latest records sent %d want %d", deliveredRecords, len(captures))
		}
		live := pair[1].live(t)
		if len(live) < len(captures) || len(live) > len(originals) {
			for _, proof := range live {
				var record serviceorigin.Record
				_ = json.Unmarshal(proof.Record, &record)
				t.Logf("live entity=%s sequence=%d", record.Publication.Entity, record.Sequence)
			}
			t.Fatalf("live remote count %d want %d; capture age %s", len(live), len(captures), time.Since(time.Unix(0, previousHostNS)))
		}
		for _, proof := range live {
			matched := false
			for _, original := range originals {
				matched = matched || bytes.Equal(proof.Record, original)
			}
			if !matched {
				t.Fatal("remote original signature payload changed")
			}
		}
		for _, capture := range captures {
			found := false
			for _, proof := range live {
				found = found || bytes.Equal(proof.Record, originals[capture.Publication.Entity])
			}
			if !found {
				t.Fatal("latest captured entity missing from remote replica")
			}
		}
		// This production path uses authenticated ReadPeerEvidence for every range,
		// then verifies whole-object digest before accepting any bytes.
		readerScope := pair[1].config.Policy.scope(pair[1].config.Policy.Grants[1], 1)
		readerBinding := pair[1].m.bindings[bindingKey(readerScope.App, readerScope.Service)]
		fetched := map[string]serviceevidence.Reference{}
		for digest, want := range uploaded {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			got, data, err := pair[1].m.fetchRemoteEvidence(ctx, readerScope, source, digest, readerBinding)
			cancel()
			sum := sha256.Sum256(data)
			if err != nil || got != want || hex.EncodeToString(sum[:]) != digest || !bytes.Equal(data, evidenceBytes[digest]) {
				t.Fatalf("authenticated source evidence transfer %s: %v", digest, err)
			}
			fetched[digest] = got
		}
		report := map[string]any{"batch": batch, "simulation_ns": previousSimulationNS, "captured_unix_ns": previousHostNS, "authenticated_fetched_source_json": fetched, "evidence_scope": "original sensor and map JSON; RGB/depth images remain Wendy Data references and are not fetched by this test", "passed": true, "transport": "Wendy Net localmesh TLS1.3 carrier + Babel routed gVisor IPv6 + mutually authenticated WorldReplicaService gRPC", "publication": "production agentmodule signed journal and verified remote replica; fixture-local commissioning", "source": base, "run_id": run, "simulation_epoch": cfg.Epoch, "simulation_anchor_unix_ns": cfg.SimulationAnchorUnixNS, "captures": captures, "received_records": len(live), "signed_originals": signedOriginals, "received_signed_originals": live, "fixture_public_roots_der": [][]byte{pair[0].cert.RootDER, pair[1].cert.RootDER}, "source_public_chain_der": pair[0].cert.ChainDER, "sighting_required": requireSighting, "proves": "one fresh captured batch; no mission/planner commands; original acquisition time preserved", "clock_authority": "explicit local test wall-clock fixture; not physical production authority"}
		encoded, _ := json.MarshalIndent(report, "", "  ")
		for name, content := range map[string][]byte{"report.json": encoded, "sensors.json": raw, "blueprint.json": blueprint} {
			path := filepath.Join(output, name)
			if err = os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
		}
		receipts = append(receipts, map[string]any{"batch": batch, "simulation_ns": previousSimulationNS, "captured_unix_ns": previousHostNS, "received_records": len(live), "report": filepath.Join(output, "report.json")})
		t.Log(fmt.Sprintf("live captured spatial records replicated: %d; report %s", len(live), filepath.Join(output, "report.json")))
	}
	if batchCount > 1 {
		summary, err := json.MarshalIndent(map[string]any{"passed": true, "batches": receipts, "same_nodes_and_publisher": true, "run_id": run, "simulation_epoch": cfg.Epoch}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(rootOutput, "report.json"), summary, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
