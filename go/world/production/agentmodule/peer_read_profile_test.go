package agentmodule

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/proofref"
	"github.com/wendylabsinc/wendy/go/world/production/rpctrace"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

// Opt-in diagnostics of real signed journal/current-authority reads using the
// direct test transport and fixed fixture clock. No live simulator is touched.
func TestSpatialReadStageProfile(t *testing.T) {
	if os.Getenv("WENDY_SPATIAL_READ_PROFILE") != "1" {
		t.Skip("explicit WENDY_SPATIAL_READ_PROFILE=1 required")
	}
	a, b := newReplicaPairConfigured(t, func(_ int, cfg *Config) {
		cfg.Policy.ExecutionDomain = "simulation"
		cfg.Policy.SampleClockDomain = spatialrecord.ClockDomain("schema-run")
		for i := range cfg.Policy.Grants {
			for j := range cfg.Policy.Grants[i].Publish {
				cfg.Policy.Grants[i].Publish[j] = serviceorigin.PublishScope{ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
			}
			for j := range cfg.Policy.Grants[i].Subscribe {
				cfg.Policy.Grants[i].Subscribe[j].ComponentType = spatialrecord.ComponentType
				cfg.Policy.Grants[i].Subscribe[j].Stream = "spatial"
			}
		}
		peer := &cfg.Replication.Peers[0]
		peer.Import[0].Component, peer.Import[0].Stream = spatialrecord.ComponentType, "spatial"
		peer.Export[0].Component, peer.Export[0].Stream = spatialrecord.ComponentType, "spatial"
	})
	startReplicaPair(t, a, b)
	writer := a.publisher(t, 0, 1)
	b.publisher(t, 1, 1)
	_, _, _, fixture := spatialSchemaFixture(t, "pose")
	original := a.publish(t, writer, fixture.Record.Publication)
	b.sync(t)
	var record serviceorigin.Record
	if err := json.Unmarshal(original.Record, &record); err != nil {
		t.Fatal(err)
	}
	selected := proofref.Source{Tenant: record.Scope.Tenant, Site: record.Scope.Site, Device: record.Scope.Device, App: record.Scope.App, Service: record.Scope.Service, Component: record.Publication.ComponentType, Stream: record.Publication.Stream}
	reader := b.config.Policy.scope(b.config.Policy.Grants[1], 1)
	operations := []struct {
		name string
		read func(context.Context) error
	}{
		{"local_snapshot_selected", func(ctx context.Context) error {
			v, e := a.m.journal.SnapshotSelected(ctx, []proofref.Source{selected})
			if e == nil && len(v) != 1 {
				t.Fatalf("local count %d", len(v))
			}
			return e
		}},
		{"remote_snapshot", func(ctx context.Context) error {
			v, e := b.m.replica.peers[a.cert.Principal].store.Snapshot(ctx)
			if e == nil && len(v) != 1 {
				t.Fatalf("remote count %d", len(v))
			}
			return e
		}},
		{"remote_filter_current", func(ctx context.Context) error {
			v, e := b.m.filterQueryCurrent(ctx, []serviceorigin.SignedRecord{original}, reader)
			if e == nil && len(v) != 1 {
				t.Fatalf("filter count %d", len(v))
			}
			return e
		}},
	}
	for _, operation := range operations {
		sink, err := rpctrace.New(rpctrace.Config{})
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		for i := 0; i < 5; i++ {
			// Advance between operations so a batched read must really persist a
			// new floor; a completely fixed clock would measure no-op flushes.
			for _, f := range []*moduleReplicaFixture{a, b} {
				f.clock.mu.Lock()
				f.clock.window.Earliest = f.clock.window.Earliest.Add(time.Millisecond)
				f.clock.window.Latest = f.clock.window.Latest.Add(time.Millisecond)
				f.clock.window.Monotonic += time.Millisecond
				f.clock.mu.Unlock()
			}
			ctx, finish := rpctrace.Begin(context.Background(), sink, rpctrace.Labels{Method: rpctrace.MethodQuery, App: reader.App, Service: reader.Service, Generation: reader.DeploymentGeneration})
			err := operation.read(ctx)
			finish(rpctrace.OK)
			if err != nil {
				t.Fatal(operation.name, err)
			}
		}
		t.Logf("%s mean elapsed=%s", operation.name, time.Since(began)/5)
		sink.Close()
		var raw bytes.Buffer
		if err := sink.Run(context.Background(), &raw); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s trace=%s", operation.name, raw.String())
	}
}
