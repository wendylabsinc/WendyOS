package spatialcapture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/jws"
	"github.com/wendylabsinc/wendy/go/world/production/serviceevidence"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
	"google.golang.org/protobuf/proto"
)

var (
	ErrStale     = errors.New("original spatial capture is expired or in the future")
	ErrUncertain = errors.New("spatial mutation outcome uncertain; publisher stopped without retry")
	ErrDuplicate = errors.New("duplicate or regressed spatial capture")
)

type Receipt struct {
	Entity           string          `json:"entity"`
	CapturedUnixNS   int64           `json:"captured_unix_ns"`
	SimulationNS     int64           `json:"simulation_ns"`
	SourceJSONSHA256 []string        `json:"source_json_sha256"`
	SignedRecordJSON json.RawMessage `json:"signed_record"`
	LineageRecordIDs []string        `json:"lineage_record_ids,omitempty"`
}

// Publisher uses the standard commissioned World app service only. The agent
// attributes peer identity and checks grants. This client cannot select device
// identity, mint delegations, admit remote records or change a map.
type Publisher struct {
	mu     sync.Mutex
	client appv1.WorldAppServiceClient
	now    func() time.Time
	fault  error
	last   map[string]int64
	run    string
	epoch  uint64
	anchor int64
}

func NewPublisher(client appv1.WorldAppServiceClient) (*Publisher, error) {
	if client == nil {
		return nil, ErrSource
	}
	return &Publisher{client: client, now: time.Now, last: map[string]int64{}}, nil
}

func (p *Publisher) fresh(o spatialrecord.Observation, request serviceorigin.PublishRequest) error {
	now := p.now()
	// This local check is an early refusal, not an authenticated time source.
	// The authoritative agent/receiver independently enforce trusted-time limits.
	if now.Before(time.Unix(0, o.CapturedUnixNS)) || !now.Before(time.Unix(0, o.CapturedUnixNS).Add(request.TTL-request.Timing.ErrorBound)) {
		return ErrStale
	}
	return nil
}
func (p *Publisher) uncertain(err error) error {
	p.fault = errors.Join(ErrUncertain, err)
	return p.fault
}

// Submit uploads exact source JSON before publishing its references. Every
// mutation gets one bounded attempt. An ambiguous acknowledgment faults this
// publisher, so a reconnect cannot accidentally reissue a completed mutation.
func (p *Publisher) Submit(ctx context.Context, c Capture) (Receipt, error) {
	if p == nil || ctx == nil {
		return Receipt{}, ErrSource
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fault != nil {
		return Receipt{}, p.fault
	}
	o, _, err := spatialrecord.ValidatePublication(c.Publication)
	if err != nil {
		return Receipt{}, err
	}
	if p.run != "" && (p.run != o.RunID || p.epoch != o.SimulationEpoch || p.anchor != o.SimulationAnchorUnixNS) {
		return Receipt{}, ErrSource
	}
	if last, ok := p.last[c.Publication.Entity]; ok && o.SimulationNS <= last {
		return Receipt{}, ErrDuplicate
	}
	if err := p.fresh(o, c.Publication); err != nil {
		return Receipt{}, err
	}
	if len(c.Evidence) != len(o.Evidence) {
		return Receipt{}, ErrSource
	}
	for _, e := range o.Evidence {
		raw, ok := c.Evidence[e.SHA256]
		if !ok || int64(len(raw)) != e.Size || digest(raw) != e.SHA256 || e.MediaType != "application/json" || e.RecordID != "source-json/"+e.SHA256 || checkJSON(raw) != nil {
			return Receipt{}, ErrSource
		}
	}
	wire, err := appv1.EncodePublish(c.Publication)
	if err != nil {
		return Receipt{}, err
	}
	for _, e := range o.Evidence {
		raw := c.Evidence[e.SHA256]
		var until int64
		for offset := 0; offset < len(raw); {
			if err := ctx.Err(); err != nil {
				return Receipt{}, err
			}
			if err := p.fresh(o, c.Publication); err != nil {
				return Receipt{}, err
			}
			end := min(offset+serviceevidence.MaxChunk, len(raw))
			rpc, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			ack, err := p.client.PutEvidence(rpc, &appv1.PutEvidenceRequest{ComponentType: c.Publication.ComponentType, Stream: c.Publication.Stream, Sha256: e.SHA256, Size: e.Size, Offset: int64(offset), Data: bytes.Clone(raw[offset:end]), ContentType: e.MediaType, RetainUntilUnixMs: until})
			cancel()
			if err != nil {
				return Receipt{}, p.uncertain(err)
			}
			if ack == nil || ack.Sha256 != e.SHA256 || ack.Size != e.Size || ack.ContentType != e.MediaType || ack.RetainUntilUnixMs <= p.now().UnixMilli() || until != 0 && until != ack.RetainUntilUnixMs {
				return Receipt{}, p.uncertain(ErrSource)
			}
			if ack.Complete {
				if ack.Received != e.Size {
					return Receipt{}, p.uncertain(ErrSource)
				}
				end = len(raw)
			} else if ack.Received != int64(end) || end == len(raw) {
				return Receipt{}, p.uncertain(ErrSource)
			}
			until = ack.RetainUntilUnixMs
			offset = end
		}
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	if err := p.fresh(o, c.Publication); err != nil {
		return Receipt{}, err
	}
	rpc, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	ack, err := p.client.Publish(rpc, wire)
	cancel()
	if err != nil {
		return Receipt{}, p.uncertain(err)
	}
	if ack == nil || !ack.Accepted || acknowledged(ack.SignedRecordJson, wire) != nil {
		return Receipt{}, p.uncertain(ErrSource)
	}
	p.run = o.RunID
	p.epoch = o.SimulationEpoch
	p.anchor = o.SimulationAnchorUnixNS
	p.last[c.Publication.Entity] = o.SimulationNS
	r := Receipt{Entity: c.Publication.Entity, CapturedUnixNS: o.CapturedUnixNS, SimulationNS: o.SimulationNS, SignedRecordJSON: bytes.Clone(ack.SignedRecordJson), LineageRecordIDs: append([]string(nil), c.LineageRecordIDs...)}
	for _, e := range o.Evidence {
		r.SourceJSONSHA256 = append(r.SourceJSONSHA256, e.SHA256)
	}
	return r, nil
}

// Acknowledgment consistency is not cryptographic proof verification. The
// commissioned private socket supplies the host boundary; remote receivers
// verify signatures, credentials and current authority through their own path.
func acknowledged(raw []byte, request *appv1.PublishRequest) error {
	if len(raw) == 0 || len(raw) > 256<<10 {
		return ErrSource
	}
	var signed serviceorigin.SignedRecord
	if jws.DecodeStrict(raw, &signed) != nil || len(signed.Signature) != 64 || len(signed.Record) == 0 || len(signed.Record) > serviceorigin.MaxRecordBytes || len(signed.Delegation.Claims) == 0 || len(signed.Delegation.Signature) == 0 || len(signed.Delegation.ChainDER) == 0 {
		return ErrSource
	}
	var record serviceorigin.Record
	if jws.DecodeStrict(signed.Record, &record) != nil || record.Version != serviceorigin.Version || record.AuthorityDomain != serviceorigin.AuthorityDomain || record.Scope.Validate() != nil || record.Scope.ExecutionDomain != "simulation" || record.Epoch == 0 || record.Sequence == 0 || record.ExpiresAtUnixMS <= record.IssuedAtUnixMS {
		return ErrSource
	}
	wire, err := appv1.EncodePublish(record.Publication)
	if err != nil || !proto.Equal(wire, request) {
		return ErrSource
	}
	var claims serviceorigin.DelegationClaims
	if jws.DecodeStrict(signed.Delegation.Claims, &claims) != nil || claims.Version != serviceorigin.Version || claims.AuthorityDomain != serviceorigin.AuthorityDomain || claims.Epoch != record.Epoch || record.DelegationSHA256 != digest(signed.Delegation.Claims) || claims.ExpiresAtUnixMS <= claims.IssuedAtUnixMS || record.IssuedAtUnixMS < claims.IssuedAtUnixMS || record.ExpiresAtUnixMS > claims.ExpiresAtUnixMS || len(claims.PublicKey) != 32 {
		return ErrSource
	}
	a, _ := json.Marshal(claims.Scope)
	b, _ := json.Marshal(record.Scope)
	if !bytes.Equal(a, b) {
		return ErrSource
	}
	for _, scope := range record.Scope.Publish {
		if scope.ComponentType == request.ComponentType && scope.Stream == request.Stream {
			return nil
		}
	}
	return ErrSource
}
