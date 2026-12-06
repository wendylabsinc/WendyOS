package spatialcapture

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"google.golang.org/grpc"
)

// Only client acknowledgment/error behavior is mocked here. The separate
// agentmodule mesh tests exercise actual signing, admission and transport.
type captureAPI struct {
	appv1.WorldAppServiceClient
	t                            *testing.T
	now                          time.Time
	puts, publications           int
	failPut, failPublish, badAck bool
	afterPut                     func()
}

func (a *captureAPI) PutEvidence(_ context.Context, p *appv1.PutEvidenceRequest, _ ...grpc.CallOption) (*appv1.PutEvidenceReply, error) {
	a.puts++
	if a.failPut {
		return nil, context.DeadlineExceeded
	}
	if a.afterPut != nil {
		a.afterPut()
	}
	return &appv1.PutEvidenceReply{Sha256: p.Sha256, Size: p.Size, ContentType: p.ContentType, Received: p.Offset + int64(len(p.Data)), Complete: p.Offset+int64(len(p.Data)) == p.Size, RetainUntilUnixMs: a.now.Add(time.Minute).UnixMilli()}, nil
}
func (a *captureAPI) Publish(_ context.Context, p *appv1.PublishRequest, _ ...grpc.CallOption) (*appv1.PublishReply, error) {
	a.publications++
	if a.failPublish {
		return nil, context.DeadlineExceeded
	}
	request, err := appv1.DecodePublish(p)
	if err != nil {
		a.t.Fatal(err)
	}
	if a.badAck {
		request.Entity = "different/pose"
	}
	tenant := "11111111-1111-4111-8111-111111111111"
	scope := serviceorigin.Scope{Tenant: tenant, Site: "test-site", Device: "spiffe://wendy.sh/tenant/" + tenant + "/device/22222222-2222-4222-8222-222222222222", App: "test.capture", Service: "sensors", DeploymentGeneration: 1, ExecutionDomain: "simulation", Publish: []serviceorigin.PublishScope{{ComponentType: p.ComponentType, Stream: p.Stream}}}
	claims, err := json.Marshal(serviceorigin.DelegationClaims{Version: serviceorigin.Version, AuthorityDomain: serviceorigin.AuthorityDomain, Scope: scope, Epoch: 1, IssuedAtUnixMS: a.now.Add(-time.Minute).UnixMilli(), ExpiresAtUnixMS: a.now.Add(time.Minute).UnixMilli(), PublicKey: make([]byte, 32)})
	if err != nil {
		a.t.Fatal(err)
	}
	record, err := json.Marshal(serviceorigin.Record{Version: serviceorigin.Version, AuthorityDomain: serviceorigin.AuthorityDomain, DelegationSHA256: digest(claims), Scope: scope, Epoch: 1, Sequence: uint64(a.publications), IssuedAtUnixMS: a.now.UnixMilli(), ExpiresAtUnixMS: a.now.Add(5 * time.Second).UnixMilli(), Publication: request})
	if err != nil {
		a.t.Fatal(err)
	}
	signed, err := json.Marshal(serviceorigin.SignedRecord{Record: record, Signature: make([]byte, 64), Delegation: serviceorigin.SignedDelegation{Claims: claims, Signature: []byte("mock signature, not proof"), ChainDER: [][]byte{[]byte("mock certificate, not proof")}}})
	if err != nil {
		a.t.Fatal(err)
	}
	return &appv1.PublishReply{Accepted: true, SignedRecordJson: signed}, nil
}
func publisherFixture(t *testing.T) (*Publisher, *captureAPI, Capture) {
	t.Helper()
	raw, bp, cfg := fixture(t)
	values, err := Convert(raw, bp, cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := &captureAPI{t: t, now: time.Unix(0, values[0].Observation.CapturedUnixNS).Add(time.Millisecond)}
	p, err := NewPublisher(api)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return api.now }
	return p, api, values[0]
}
func TestPublisherEvidenceThenExactAckAndNoDuplicate(t *testing.T) {
	p, api, c := publisherFixture(t)
	receipt, err := p.Submit(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if api.puts != 2 || api.publications != 1 || receipt.CapturedUnixNS != c.Observation.CapturedUnixNS || len(receipt.SourceJSONSHA256) != 2 {
		t.Fatal("wrong upload or receipt")
	}
	if _, err = p.Submit(context.Background(), c); !errors.Is(err, ErrDuplicate) {
		t.Fatal("duplicate accepted", err)
	}
	if api.puts != 2 || api.publications != 1 {
		t.Fatal("duplicate retried a mutation")
	}
}
func TestPublisherNeverRefreshesExpiredOrFutureCapture(t *testing.T) {
	for _, age := range []time.Duration{-time.Millisecond, 5 * time.Second} {
		t.Run(age.String(), func(t *testing.T) {
			p, api, c := publisherFixture(t)
			api.now = time.Unix(0, c.Observation.CapturedUnixNS).Add(age)
			if _, err := p.Submit(context.Background(), c); !errors.Is(err, ErrStale) {
				t.Fatal("invalid original time admitted", err)
			}
			if api.puts != 0 || api.publications != 0 {
				t.Fatal("stale source caused mutation")
			}
		})
	}
	p, api, c := publisherFixture(t)
	api.afterPut = func() { api.now = api.now.Add(6 * time.Second) }
	if _, err := p.Submit(context.Background(), c); !errors.Is(err, ErrStale) {
		t.Fatal("capture refreshed during upload", err)
	}
	if api.publications != 0 {
		t.Fatal("expired after evidence upload but published")
	}
}
func TestPublisherFaultsAfterUnknownMutationAndMismatchedAck(t *testing.T) {
	for _, mode := range []string{"put timeout", "publish timeout", "wrong signed payload"} {
		t.Run(mode, func(t *testing.T) {
			p, api, c := publisherFixture(t)
			api.failPut = mode == "put timeout"
			api.failPublish = mode == "publish timeout"
			api.badAck = mode == "wrong signed payload"
			if _, err := p.Submit(context.Background(), c); !errors.Is(err, ErrUncertain) {
				t.Fatal("ambiguous write did not fault", err)
			}
			puts, publications := api.puts, api.publications
			api.failPut = false
			api.failPublish = false
			api.badAck = false
			if _, err := p.Submit(context.Background(), c); !errors.Is(err, ErrUncertain) {
				t.Fatal("faulted writer resumed", err)
			}
			if api.puts != puts || api.publications != publications {
				t.Fatal("uncertain mutation retried")
			}
		})
	}
}
func TestPublisherChecksSourceBytesBeforeAnyWrite(t *testing.T) {
	p, api, c := publisherFixture(t)
	for hash := range c.Evidence {
		c.Evidence[hash] = []byte(`{"different":true}`)
		break
	}
	if _, err := p.Submit(context.Background(), c); err == nil {
		t.Fatal("wrong evidence bytes admitted")
	}
	if api.puts != 0 || api.publications != 0 {
		t.Fatal("invalid evidence caused mutation")
	}
}
