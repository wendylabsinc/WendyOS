package osupdate

import (
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"strings"
	"time"
)

// Baseline is the pre-install snapshot used to reject stale reboot receipts.
type Baseline struct {
	RecordCleared bool
	PreVersion    string
	ResultAtUnix  int64
	BootedSlot    string
}

func (baseline Baseline) Fresh(resp *agentpb.GetOSUpdateStatusResponse, now time.Time) bool {
	// Agents that clear the previous receipt can report a fresh result even
	// when the device clock is behind the CLI or moved backwards during boot.
	clearedResult := baseline.RecordCleared && baseline.PreVersion != "" &&
		resp.GetOldOsVersion() == baseline.PreVersion && resp.GetHasResult() &&
		resp.GetOutcome() != agentpb.GetOSUpdateStatusResponse_OUTCOME_UNSPECIFIED
	if (!HasRecentResult(resp, now) && !clearedResult) ||
		(baseline.ResultAtUnix != 0 && (resp.GetCreatedAtUnix() == baseline.ResultAtUnix ||
			(!clearedResult && resp.GetCreatedAtUnix() < baseline.ResultAtUnix))) {
		return false
	}
	// A/B OTA installs the inactive slot. A still-booted old slot alongside a
	// committed record is contradictory, even when both images share a version.
	if resp.GetOutcome() == agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED &&
		baseline.BootedSlot != "" && resp.GetEngineStatus().GetCurrentSlot() != "" &&
		resp.GetEngineStatus().GetCurrentSlot() == baseline.BootedSlot {
		return false
	}
	return true
}

// A successful A/B install writes the inactive slot, then boots and commits
// it. Some fielded devices retain an old agent result record even after the
// updater has committed the new slot. For a same-version image, a changed,
// booted updater slot with no pending work is sufficient independent evidence
// that this install succeeded. The U-Boot connector does not report rootfs
// health, so also require its bootloader to have disarmed the trial and pinned
// the running slot. The updater can clear pending state after MarkGood fails.
// Require an unambiguous A/B snapshot;
// a changed version alone follows the existing fallback below.
func (baseline Baseline) VerifiedSlotSwitch(resp *agentpb.GetOSUpdateStatusResponse, rpcErr error, preVersion, postVersion string) bool {
	if rpcErr != nil || preVersion == "" || preVersion != postVersion ||
		(baseline.BootedSlot != "A" && baseline.BootedSlot != "B") {
		return false
	}
	engine := resp.GetEngineStatus()
	if engine == nil || engine.GetPending() != nil || engine.GetCurrentSlot() == "" ||
		engine.GetCurrentSlot() == baseline.BootedSlot {
		return false
	}
	if engine.GetConnector() == "ubootenv" && !VerifiedUBootCommit(engine) {
		return false
	}
	want := "A"
	if baseline.BootedSlot == "A" {
		want = "B"
	}
	if engine.GetCurrentSlot() != want {
		return false
	}
	if len(engine.GetSlots()) != 2 {
		return false
	}
	bootedCount := 0
	targetHealthy := false
	seen := make(map[string]bool, 2)
	for _, slot := range engine.GetSlots() {
		name := slot.GetSlot()
		if (name != "A" && name != "B") || seen[name] {
			return false
		}
		seen[name] = true
		if slot.GetBooted() {
			bootedCount++
		}
		if slot.GetSlot() == want && slot.GetBooted() &&
			(slot.GetRootfsHealth() == "normal" ||
				(engine.GetConnector() == "ubootenv" && slot.GetRootfsHealth() == "")) {
			targetHealthy = true
		}
	}
	return seen["A"] && seen["B"] && bootedCount == 1 && targetHealthy
}

// U-Boot has no per-slot rootfs health field. Its environment must confirm
// both that the trial is disarmed and that the next boot selects this slot.
// Missing or unknown diagnostics cannot establish a committed boot.
func VerifiedUBootCommit(engine *agentpb.OSUpdateEngineStatus) bool {
	var bootSlot string
	switch engine.GetCurrentSlot() {
	case "A":
		bootSlot = "0"
	case "B":
		bootSlot = "1"
	default:
		return false
	}
	diagnostics := engine.GetDiagnostics()
	return diagnostics["wendyos_upgrade_available"] == "0" && diagnostics["wendyos_boot_slot"] == bootSlot
}

// osUpdateResultMaxAge guards against mistaking a record left over from a
// previous update attempt for the one that just completed.
const osUpdateResultMaxAge = 30 * time.Minute

func HasRecentResult(resp *agentpb.GetOSUpdateStatusResponse, now time.Time) bool {
	return resp.GetHasResult() &&
		resp.GetOutcome() != agentpb.GetOSUpdateStatusResponse_OUTCOME_UNSPECIFIED &&
		now.Sub(time.Unix(resp.GetCreatedAtUnix(), 0)) <= osUpdateResultMaxAge
}

// RollbackReason classifies why an OS update was rolled back. The CLI used to
// state "critical services failed healthchecks" for every rollback, which is
// false whenever the update backend runs its own health gate: wendyos-update's
// boot verifier marks a deployment failed *before* commit when the new slot
// never booted, so /etc/wendyos-update/health.d never runs at all. Reporting a
// healthcheck failure then points the reader at the wrong layer entirely
// (WDY-2200).
type RollbackReason int

const (
	// Unknown: the record does not say why. The CLI reports the
	// rollback and the captured reason without naming a cause of its own.
	Unknown RollbackReason = iota
	// Healthchecks: a critical service failed, so the agent's own
	// CheckAll rejected the update. This is a genuine healthcheck failure.
	Healthchecks
	// NotBooted: the new OS never produced a healthy boot — the
	// firmware fell back to the old slot, or the deployment was already marked
	// failed — so no healthcheck was ever reached.
	NotBooted
)

// updaterNeverBootedMarkers are substrings of a wendyos-update commit rejection
// that mean the new slot never booted. They are matched on the note because the
// exit code cannot distinguish these cases: the CLI contract's exit 4 covers
// both platform-verification and health.d failures, while an already-marked-
// failed deployment exits 1. An unmatched note yields Unknown,
// which asserts nothing — the property that matters is that the CLI never claims
// a healthcheck failure it cannot substantiate.
//
// A structured reason field on the agent's status response would remove this
// matching entirely; until then, matching the note keeps every already-deployed
// agent honest, because they all report it.
var updaterNeverBootedMarkers = []string{
	"is marked failed",  // engine.Commit: pending update <x> is marked failed
	"firmware fallback", // engine.Commit / VerifyBoot: booted slot != target slot
	"never swapped",     // engine.Commit: written but never swapped
}

// updaterHealthcheckMarker matches engine.HookError for the gating health phase,
// which formats as `health hook "<name>" failed: <err>`. The delegated path
// reports no per-service results, so without this a genuine
// /etc/wendyos-update/health.d rejection would fall through to
// Unknown and discard the one thing the record does establish.
const updaterHealthcheckMarker = "health hook"

// ClassifyRollback determines why an update was rolled back. A failed service
// is decisive: only the agent-run CheckAll path populates service results, and
// it records only failures it actually observed. The never-booted markers are
// checked before the health marker because the boot verifier marks a deployment
// failed before commit ever reaches health.d, so a record carrying both is a
// never-booted one.
func ClassifyRollback(services []*agentpb.GetOSUpdateStatusResponse_ServiceResult, note string) RollbackReason {
	for _, svc := range services {
		if svc.GetStatus() == agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED {
			return Healthchecks
		}
	}
	lowered := strings.ToLower(note)
	for _, marker := range updaterNeverBootedMarkers {
		if strings.Contains(lowered, marker) {
			return NotBooted
		}
	}
	if strings.Contains(lowered, updaterHealthcheckMarker) {
		return Healthchecks
	}
	return Unknown
}
