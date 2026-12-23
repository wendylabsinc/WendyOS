package replication

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/proofref"
	"github.com/wendylabsinc/wendy/go/world/production/sensorrecord"
	"github.com/wendylabsinc/wendy/go/world/production/serviceevidence"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func TestSpatialEvidenceJSONExactSourceMIMEAndCurrentPolicy(t *testing.T) {
	f := setup(t)
	s := source(deviceA)
	s.Component = spatialrecord.ComponentType
	s.Stream = "spatial"
	owner := evidenceOwner(s)
	ownerHash, err := owner.SHA256()
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"original":"sensor API JSON"}`)
	ref := serviceevidence.Reference{Owner: owner, OwnerSHA256: ownerHash, SHA256: hash(data), Size: int64(len(data)), ContentType: "application/json", RetainUntilUnixMS: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).UnixMilli()}
	for _, svc := range []*Service{f.a, f.b} {
		svc.cfg.Authorize = func(context.Context, Identity, Direction) (Access, error) {
			return Access{Generation: f.generation.Load(), Sources: []proofref.Source{s}}, nil
		}
	}
	reads := 0
	mime := "application/json"
	revoke := false
	f.a.cfg.ReadEvidence = func(_ context.Context, peer Identity, generation uint64, got proofref.Source, q serviceevidence.GetRequest) (serviceevidence.GetResponse, error) {
		reads++
		if peer != identity(deviceB) || generation != f.generation.Load() || got != s || q.SHA256 != ref.SHA256 {
			return serviceevidence.GetResponse{}, ErrDenied
		}
		out := serviceevidence.GetResponse{Reference: ref, Offset: q.Offset, Data: bytes.Clone(data[q.Offset:min(ref.Size, q.Offset+int64(q.Length))])}
		out.ContentType = mime
		if revoke {
			f.generation.Add(1)
		}
		return out, nil
	}
	q := serviceevidence.GetRequest{SHA256: ref.SHA256, Length: MaxEvidenceRangeBytes}
	got, err := f.b.ReadPeerEvidence(context.Background(), deviceA, s, q)
	if err != nil || got.Reference != ref || !bytes.Equal(got.Data, data) {
		t.Fatal("JSON transfer changed original reference", err)
	}
	before := reads
	for _, change := range []func(*proofref.Source){func(v *proofref.Source) { v.Device = deviceC }, func(v *proofref.Source) { v.App = "other.app" }, func(v *proofref.Source) { v.Stream = "other" }, func(v *proofref.Source) { v.Component = sensorrecord.ComponentType }} {
		wrong := s
		change(&wrong)
		if got, err := f.b.ReadPeerEvidence(context.Background(), deviceA, wrong, q); err == nil || len(got.Data) != 0 {
			t.Fatal("wrong source exposed JSON")
		}
	}
	if reads != before {
		t.Fatal("wrong grant reached original evidence callback")
	}
	for _, bad := range []string{"image/png", "audio/wav", "application/octet-stream", "application/json; charset=utf-8"} {
		mime = bad
		if got, err := f.b.ReadPeerEvidence(context.Background(), deviceA, s, q); err == nil || len(got.Data) != 0 {
			t.Fatal("spatial evidence MIME widened", bad)
		}
	}
	mime = "application/json"
	revoke = true
	if got, err := f.b.ReadPeerEvidence(context.Background(), deviceA, s, q); err == nil || len(got.Data) != 0 {
		t.Fatal("source policy revocation leaked response")
	}
}

func TestSensorEvidenceCannotCarrySpatialJSON(t *testing.T) {
	f, s, ref := evidenceFixture(t, []byte(`{"json":true}`))
	read := f.a.cfg.ReadEvidence
	f.a.cfg.ReadEvidence = func(ctx context.Context, p Identity, g uint64, s proofref.Source, q serviceevidence.GetRequest) (serviceevidence.GetResponse, error) {
		out, err := read(ctx, p, g, s, q)
		out.ContentType = "application/json"
		return out, err
	}
	if got, err := f.b.ReadPeerEvidence(context.Background(), deviceA, s, serviceevidence.GetRequest{SHA256: ref.SHA256, Length: MaxEvidenceRangeBytes}); err == nil || len(got.Data) != 0 {
		t.Fatal("sensor stream accepted spatial JSON")
	}
}
