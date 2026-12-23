package deployment

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// State represents the outcome of the specific instruction being tracked.
type State string

const (
	Running     State = "running"
	Installed   State = "installed"
	Downloading State = "downloading"
	Waiting     State = "waiting"
	Failed      State = "failed"
)

type Reason uint8

const (
	None Reason = iota
	EarlierRelease
	Starting
	Retrying
	StartFailed
	PullRefused
	Rejected
	Offline
	AwaitingInstruction
	HeldForSecrets
)

// DeviceState ignores reports of earlier postbox entries and releases.
func DeviceState(s *cloudpb.AssetApp, isOnline bool, sent int64) (State, Reason) {
	if s.GetStatementPending() || s.GetPostboxEntryId() < sent {
		return waitingState(isOnline)
	}
	switch s.GetOutcome() {
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_APPLIED:
		if s.GetReportedReleaseId() != s.GetAppReleaseId() {
			if !isOnline {
				return waitingState(false)
			}
			return Waiting, EarlierRelease
		}
		if s.GetDesiredState() == cloudpb.Running_STOPPED {
			return Installed, None
		}
		return Running, None
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_PULLING:
		return Downloading, None
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_NOT_STARTED:
		return Downloading, Starting
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_PULL_RETRYING:
		return Waiting, Retrying
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED:
		return Failed, StartFailed
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_PULL_REFUSED:
		return Failed, PullRefused
	case cloudpb.ApplyOutcome_APPLY_OUTCOME_REJECTED_SIGNATURE, cloudpb.ApplyOutcome_APPLY_OUTCOME_REJECTED_TARGET,
		cloudpb.ApplyOutcome_APPLY_OUTCOME_REJECTED_STALE, cloudpb.ApplyOutcome_APPLY_OUTCOME_REJECTED_DIGEST,
		cloudpb.ApplyOutcome_APPLY_OUTCOME_REJECTED_UNWRAP:
		return Failed, Rejected
	}
	return waitingState(isOnline)
}

func waitingState(isOnline bool) (State, Reason) {
	if !isOnline {
		return Waiting, Offline
	}
	return Waiting, AwaitingInstruction
}

type Progress struct {
	ID, Name string
	State    State
	Reason   Reason
}

// Statement identifies an accepted instruction. Until Cloud delivers it,
// only the signed correlation ID identifies a matching device report.
type Statement struct {
	Entry         int64
	CorrelationID string
}

// WatchOptions.Sent limits progress to the given device URIs and postbox
// entries. A nil map includes the whole deployment. Online is keyed by ID.
type WatchOptions struct {
	Online            map[string]bool
	Sent              map[string]Statement
	Follow            bool
	Timeout, Interval time.Duration
	Changed           func(Progress)
}

type Summary struct {
	Counts   map[State]int
	Total    int
	Pending  []string
	TimedOut bool
}

// Watch reports changes synchronously. On timeout it returns the last
// summary with TimedOut set. Cancellation only stops observation.
func (op Client) Watch(ctx context.Context, d *cloudpb.Deployment, o WatchOptions) (Summary, error) {
	shown := map[string]Progress{}
	deadline := time.Now().Add(o.Timeout)
	if o.Interval <= 0 {
		o.Interval = 3 * time.Second
	}
	for {
		if err := ctx.Err(); err != nil {
			return Summary{}, err
		}
		rows, err := op.DeviceStates(ctx, d.GetAppId(), d.GetId())
		if err != nil {
			return Summary{}, err
		}
		out := Summary{Counts: map[State]int{}}
		unreported := maps.Clone(o.Sent)
		for _, r := range rows {
			id := r.GetAssetId()
			uri := certs.DeviceSPIFFEURI(op.OrganizationID, id)
			entry, wasSent := o.Sent[uri]
			if o.Sent != nil && !wasSent {
				continue
			}
			delete(unreported, uri)
			out.Total++
			state, reason := DeviceState(r.GetState(), o.Online[id], entry.Entry)
			if wasSent && entry.Entry == 0 && (entry.CorrelationID == "" || r.GetState().GetCorrelationId() != entry.CorrelationID) {
				state, reason = Waiting, HeldForSecrets
			}
			out.Counts[state]++
			if state != Running && state != Installed && state != Failed {
				out.Pending = append(out.Pending, r.GetAssetName())
			}
			value := Progress{id, r.GetAssetName(), state, reason}
			if o.Changed != nil && shown[id] != value {
				shown[id] = value
				o.Changed(value)
			}
		}
		// Cloud may list a device after acknowledging its instruction.
		for _, uri := range slices.Sorted(maps.Keys(unreported)) {
			out.Pending = append(out.Pending, strings.TrimPrefix(uri, certs.DeviceSPIFFEURI(op.OrganizationID, "")))
			out.Counts[Waiting]++
			out.Total++
		}
		if !o.Follow || len(out.Pending) == 0 {
			return out, nil
		}
		wait := o.Interval
		if o.Timeout > 0 {
			wait = min(wait, time.Until(deadline))
			if wait <= 0 {
				out.TimedOut = true
				return out, nil
			}
		}
		select {
		case <-ctx.Done():
			return Summary{}, ctx.Err()
		case <-time.After(wait):
		}
	}
}
