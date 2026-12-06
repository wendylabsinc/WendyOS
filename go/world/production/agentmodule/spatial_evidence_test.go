package agentmodule

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/proofref"
	"github.com/wendylabsinc/wendy/go/world/production/serviceaccess"
	"github.com/wendylabsinc/wendy/go/world/production/serviceevidence"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func TestSpatialJSONRemoteStoreUsesExactSourceAndOriginalRetention(t *testing.T) {
	a, b := newReplicaPairConfigured(t, func(_ int, c *Config) {
		c.Policy.ExecutionDomain = "simulation"
		c.Policy.SampleClockDomain = "simulation:json-test"
		base := filepath.Dir(c.JournalPath)
		c.EvidenceDirectory = filepath.Join(base, "evidence")
		peer := &c.Replication.Peers[0]
		peer.EvidencePath = filepath.Join(base, "remote-evidence")
		local := serviceaccess.Source{App: "spatial.app", Service: "sensors", ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
		remote := local
		remote.Device = peer.Device
		c.Policy.Grants = []Grant{{App: local.App, Service: local.Service, Publish: []serviceorigin.PublishScope{{ComponentType: local.ComponentType, Stream: local.Stream}}}, {App: local.App, Service: "reader", Subscribe: []serviceaccess.Source{local, remote}}}
		selector := func(device string) proofref.Source {
			return proofref.Source{Tenant: c.Policy.Tenant, Site: c.Policy.Site, Device: device, App: local.App, Service: local.Service, Component: local.ComponentType, Stream: local.Stream}
		}
		peer.Import = []proofref.Source{selector(peer.Device)}
		peer.Export = []proofref.Source{selector(c.Policy.Device)}
	})
	for _, node := range []*moduleReplicaFixture{a, b} {
		if err := node.m.StartReplication(context.Background(), node.transport()); err != nil {
			t.Fatal(err)
		}
	}
	a.publisher(t, 1, 1)
	scope := a.config.Policy.scope(a.config.Policy.Grants[1], 1)
	reader := a.m.bindings[bindingKey(scope.App, scope.Service)]
	source := serviceaccess.Source{Device: b.cert.Principal, App: "spatial.app", Service: "sensors", ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
	data := bytes.Repeat([]byte(" "), serviceevidence.MaxChunk+1)
	data = append(data, []byte(`{"input_record_id":"run/42","note":"source JSON"}`)...)
	want := putMedia(t, b, source, data, "application/json", moduleTestNow.Add(time.Minute).UnixMilli())
	ref, raw, err := a.m.fetchRemoteEvidence(context.Background(), scope, source, want.SHA256, reader)
	if err != nil || ref != want || !bytes.Equal(raw, data) {
		t.Fatal("spatial JSON native evidence read failed", err)
	}
	store := a.m.evidenceStore(want.Owner)
	if store == nil {
		t.Fatal("spatial exact-owner cache missing")
	}
	if err := retainRemoteEvidence(context.Background(), store, ref, raw); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), want.Owner, serviceevidence.GetRequest{SHA256: want.SHA256, Length: 31})
	if err != nil || got.Reference != want || !bytes.Equal(got.Data, data[:31]) {
		t.Fatal("cache changed source or retention", err)
	}
	for _, change := range []func(*serviceaccess.Source){func(s *serviceaccess.Source) { s.Service = "other" }, func(s *serviceaccess.Source) { s.Stream = "other" }, func(s *serviceaccess.Source) { s.ComponentType = "wendy.sensor.capture.v1" }, func(s *serviceaccess.Source) { s.Device = a.cert.Principal }} {
		wrong := source
		change(&wrong)
		if _, body, err := a.m.fetchRemoteEvidence(context.Background(), scope, wrong, want.SHA256, reader); err == nil || len(body) != 0 {
			t.Fatal("wrong source fetched JSON")
		}
	}
	a.policyOK.Store(false)
	if _, body, err := a.m.fetchRemoteEvidence(context.Background(), scope, source, want.SHA256, reader); err == nil || len(body) != 0 {
		t.Fatal("revoked reader retained JSON access")
	}
}
