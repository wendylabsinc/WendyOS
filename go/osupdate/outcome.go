package osupdate

import (
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Outcome describes the evidence for an update after reboot. A changed
// version alone is weaker evidence than a verified commit.
type Outcome int

const (
	// Unverified means neither a fresh receipt nor a running version was available.
	Unverified Outcome = iota
	// Unchanged cannot distinguish a successful reinstall from a rollback.
	Unchanged
	// VersionChanged means only the new running version was observed.
	VersionChanged
	// SlotSwitched is an independently verified same-version A/B transition.
	SlotSwitched
	// Committed means the boot health gate accepted the update.
	Committed
	// Pending contradicts the commit receipt because the updater is still busy.
	Pending
	// BootUnconfirmed means the U-Boot trial has not demonstrably been disarmed.
	BootUnconfirmed
	// SlotUnhealthy means the committed slot is not booted or healthy.
	SlotUnhealthy
	// VersionMismatch means the commit names a different running version.
	VersionMismatch
	RolledBack
	RollbackFailed
	CommitFailed
)

// Result combines post-reboot observations from one connection. StatusErr
// distinguishes an unsupported status RPC from a transient failure. A failed
// version probe need not invalidate a fresh commit or rollback receipt.
type Result struct {
	Outcome        Outcome
	RollbackReason RollbackReason
	Status         *agentpb.GetOSUpdateStatusResponse
	Version        *agentpb.GetAgentVersionResponse
	StatusErr      error
	VersionErr     error
}

// ShouldPoll reports whether another status observation can still provide
// stronger evidence. Callers must bound polling, as Monitor.AwaitOutcome does.
// Never reapply the update in response to this signal.
func (r Result) ShouldPoll() bool {
	if status.Code(r.StatusErr) == codes.Unimplemented {
		return false
	}
	switch r.Outcome {
	case Unverified, Unchanged, VersionChanged:
		return true
	default:
		return false
	}
}

// Assess compares a post-reboot snapshot against the pre-install baseline.
// A fresh terminal record takes priority over slot and version evidence,
// including when the record reports a failed rollback.
func (b Baseline) Assess(resp *agentpb.GetOSUpdateStatusResponse, rpcErr error, version *agentpb.GetAgentVersionResponse, now time.Time) Result {
	result := Result{Status: resp, StatusErr: rpcErr, Version: version}
	running := version.GetOsVersion()
	if rpcErr != nil || !b.Fresh(resp, now) {
		switch {
		case b.VerifiedSlotSwitch(resp, rpcErr, b.PreVersion, running):
			result.Outcome = SlotSwitched
		case running == "":
			result.Outcome = Unverified
		case running == b.PreVersion:
			result.Outcome = Unchanged
		default:
			result.Outcome = VersionChanged
		}
		return result
	}
	switch resp.GetOutcome() {
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED:
		result.Outcome = checkCommit(resp, running)
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK:
		result.Outcome = RolledBack
		result.RollbackReason = ClassifyRollback(resp.GetServices(), resp.GetNote())
	case agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLBACK_FAILED:
		result.Outcome = RollbackFailed
		result.RollbackReason = ClassifyRollback(resp.GetServices(), resp.GetNote())
	default:
		result.Outcome = CommitFailed
	}
	return result
}

func checkCommit(resp *agentpb.GetOSUpdateStatusResponse, running string) Outcome {
	// Older agents lack an engine snapshot. Newer ones must agree with the
	// health record on pending work, trial confirmation and booted slot health.
	if engine := resp.GetEngineStatus(); engine != nil {
		if engine.GetPending() != nil {
			return Pending
		}
		if engine.GetConnector() == "ubootenv" && !VerifiedUBootCommit(engine) {
			return BootUnconfirmed
		}
		for _, slot := range engine.GetSlots() {
			if slot.GetSlot() == engine.GetCurrentSlot() && engine.GetCurrentSlot() != "" &&
				(!slot.GetBooted() || (slot.GetRootfsHealth() != "" && slot.GetRootfsHealth() != "normal")) {
				return SlotUnhealthy
			}
		}
	}
	if running != "" && resp.GetNewOsVersion() != "" && running != resp.GetNewOsVersion() {
		return VersionMismatch
	}
	return Committed
}
