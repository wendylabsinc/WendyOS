package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialcapture"
	"google.golang.org/grpc"
)

func testDigest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func marshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func loopFixture(t *testing.T) (spatialcapture.Config, []byte, func(int64, int64, uint64, bool) []byte) {
	t.Helper()
	body := []byte(`{"schema":"wendy.courtyard.blueprint.v1","frame":"courtyard ENU floor origin","bounds":{"x":[-3,3],"y":[-2,2]},"objects":[]}`)
	id := testDigest(body)
	bp := append(append([]byte(nil), body[:len(body)-1]...), []byte(`,"id":"`+id+`"}`)...)
	cfg := spatialcapture.Config{RunID: "test-run", ScenarioVersion: "test-v1", Epoch: 1, SimulationAnchorUnixNS: time.Now().Add(-time.Minute).UnixNano(), Frame: world.FrameRef{ID: "courtyard", Revision: id}, Stream: "spatial", ClockErrorBound: time.Millisecond, GroundHeightM: .3, GroundHeightVarianceM2: .04, GroundTiltVarianceRad2: .01, SightingHeightVarianceM2: .04}
	snapshot := func(sim, captured int64, epoch uint64, ready bool) []byte {
		stamp := map[string]any{"epoch": epoch, "simulation_ns": sim, "host_unix_ns": captured, "capture_id": "1/42"}
		return marshal(t, map[string]any{"ready": ready, "epoch": epoch, "simulation_ns": sim, "run_id": cfg.RunID, "simulation_anchor_unix_ns": cfg.SimulationAnchorUnixNS, "stamp": stamp, "error": nil,
			"poses":        map[string]any{"inspector": map[string]any{"trusted": true, "epoch": epoch, "simulation_ns": sim, "pose": []float64{1, 2, .1}, "covariance": [][]float64{{.01, 0, 0}, {0, .01, 0}, {0, 0, .001}}, "method": "measured planar LiDAR matched to static blueprint", "confidence": .8, "blueprint_id": id}},
			"observations": map[string]any{"inspector": map[string]any{"accepted": false, "stamp": stamp}}})
	}
	return cfg, bp, snapshot
}

type loopAPI struct {
	appv1.WorldAppServiceClient
	t               *testing.T
	puts, publishes int
	fail            bool
}

func (a *loopAPI) PutEvidence(_ context.Context, p *appv1.PutEvidenceRequest, _ ...grpc.CallOption) (*appv1.PutEvidenceReply, error) {
	a.puts++
	if _, err := appv1.DecodePutEvidence(p); err != nil {
		a.t.Fatal("standard wire decoder refused source JSON", err)
	}
	return &appv1.PutEvidenceReply{Sha256: p.Sha256, Size: p.Size, ContentType: p.ContentType, Received: p.Size, Complete: true, RetainUntilUnixMs: time.Now().Add(time.Hour).UnixMilli()}, nil
}
func (a *loopAPI) Publish(_ context.Context, p *appv1.PublishRequest, _ ...grpc.CallOption) (*appv1.PublishReply, error) {
	a.publishes++
	if a.fail {
		return nil, context.DeadlineExceeded
	}
	publication, err := appv1.DecodePublish(p)
	if err != nil {
		a.t.Fatal(err)
	}
	tenant := "11111111-1111-4111-8111-111111111111"
	scope := serviceorigin.Scope{Tenant: tenant, Site: "test", Device: "spiffe://wendy.sh/tenant/" + tenant + "/device/22222222-2222-4222-8222-222222222222", App: "test.capture", Service: "sensors", DeploymentGeneration: 1, ExecutionDomain: "simulation", Publish: []serviceorigin.PublishScope{{ComponentType: p.ComponentType, Stream: p.Stream}}}
	now := time.Now()
	claims := marshal(a.t, serviceorigin.DelegationClaims{Version: serviceorigin.Version, AuthorityDomain: serviceorigin.AuthorityDomain, Scope: scope, Epoch: 1, IssuedAtUnixMS: now.Add(-time.Minute).UnixMilli(), ExpiresAtUnixMS: now.Add(time.Minute).UnixMilli(), PublicKey: make([]byte, 32)})
	record := marshal(a.t, serviceorigin.Record{Version: serviceorigin.Version, AuthorityDomain: serviceorigin.AuthorityDomain, DelegationSHA256: testDigest(claims), Scope: scope, Epoch: 1, Sequence: uint64(a.publishes), IssuedAtUnixMS: now.UnixMilli(), ExpiresAtUnixMS: now.Add(time.Second).UnixMilli(), Publication: publication})
	proof := serviceorigin.SignedRecord{Record: record, Signature: make([]byte, 64), Delegation: serviceorigin.SignedDelegation{Claims: claims, Signature: []byte("client-test-only"), ChainDER: [][]byte{[]byte("client-test-only")}}}
	return &appv1.PublishReply{Accepted: true, SignedRecordJson: marshal(a.t, proof)}, nil
}

func TestContinuousSamePublisherSkipsWithoutRenewingAndStopsOnScopeChange(t *testing.T) {
	cfg, bp, snapshot := loopFixture(t)
	api := &loopAPI{t: t}
	publisher, err := spatialcapture.NewPublisher(api)
	if err != nil {
		t.Fatal(err)
	}
	captured := time.Now().Add(-time.Second).UnixNano()
	calls := 0
	var receipts []spatialcapture.Receipt
	acquire := func(context.Context) ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1:
			return nil, nil, errUnavailable
		case 2:
			return snapshot(100, captured, 1, false), bp, nil
		case 3, 4:
			return snapshot(100, captured, 1, true), bp, nil
		case 5:
			return snapshot(101, time.Now().Add(-10*time.Second).UnixNano(), 1, true), bp, nil
		case 6:
			return snapshot(102, captured, 1, true), bp, nil
		default:
			return snapshot(103, captured, 2, false), bp, nil
		}
	}
	result, err := publishLoop(context.Background(), cfg, 3*time.Second, 125*time.Millisecond, acquire, publisher, func(r spatialcapture.Receipt) error { receipts = append(receipts, r); return nil })
	if !errors.Is(err, spatialcapture.ErrScopeChanged) || result.Published != 2 || result.SkippedUnavailable != 2 || result.SkippedDuplicate != 1 || result.SkippedStale != 1 || calls != 7 {
		t.Fatalf("unexpected result %+v calls=%d err=%v", result, calls, err)
	}
	if api.puts != 4 || api.publishes != 2 {
		t.Fatal("skipped captures mutated evidence/publication")
	}
	for _, r := range receipts {
		if r.CapturedUnixNS != captured {
			t.Fatal("original capture time renewed")
		}
	}
}

func TestContinuousFaultsOnUncertainMutationWithoutAnotherAcquisition(t *testing.T) {
	cfg, bp, snapshot := loopFixture(t)
	api := &loopAPI{t: t, fail: true}
	publisher, err := spatialcapture.NewPublisher(api)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	result, err := publishLoop(context.Background(), cfg, time.Second, 125*time.Millisecond, func(context.Context) ([]byte, []byte, error) {
		calls++
		return snapshot(100, time.Now().Add(-time.Second).UnixNano(), 1, true), bp, nil
	}, publisher, func(spatialcapture.Receipt) error { return nil })
	if !errors.Is(err, spatialcapture.ErrUncertain) || calls != 1 || api.publishes != 1 || result.Published != 0 {
		t.Fatal("unknown write retried", calls, result, err)
	}
}

func TestContinuousDurationAndCancellationStopReadLoop(t *testing.T) {
	cfg, _, _ := loopFixture(t)
	publisher, err := spatialcapture.NewPublisher(&loopAPI{t: t})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	result, err := publishLoop(context.Background(), cfg, 25*time.Millisecond, 125*time.Millisecond, func(ctx context.Context) ([]byte, []byte, error) {
		<-ctx.Done()
		return nil, nil, errors.Join(errUnavailable, ctx.Err())
	}, publisher, func(spatialcapture.Receipt) error { return nil })
	if err != nil || result.Published != 0 || time.Since(started) > time.Second {
		t.Fatal("bounded read loop did not finish", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err = publishLoop(ctx, cfg, time.Second, 125*time.Millisecond, func(ctx context.Context) ([]byte, []byte, error) {
		calls++
		cancel()
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}, publisher, func(spatialcapture.Receipt) error { return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("cancelled loop resumed", err)
	}
}

func TestSourceScopeChangesAreNotAvailabilitySkips(t *testing.T) {
	cfg, bp, snapshot := loopFixture(t)
	raw := snapshot(100, time.Now().UnixNano(), 1, false)
	for _, field := range []string{"run_id", "simulation_anchor_unix_ns"} {
		var value map[string]json.RawMessage
		if json.Unmarshal(raw, &value) != nil {
			t.Fatal("fixture")
		}
		if field == "run_id" {
			value[field] = json.RawMessage(`"different"`)
		} else {
			value[field] = json.RawMessage(`123`)
		}
		if _, err := spatialcapture.SourceReady(marshal(t, value), bp, cfg); !errors.Is(err, spatialcapture.ErrScopeChanged) {
			t.Fatal("changed scope skipped", field, err)
		}
	}
	wrong := cfg
	wrong.Frame.Revision = testDigest([]byte("different"))
	if _, err := spatialcapture.SourceReady(raw, bp, wrong); !errors.Is(err, spatialcapture.ErrScopeChanged) {
		t.Fatal("changed blueprint skipped", err)
	}
}
