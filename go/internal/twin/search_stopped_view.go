package twin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type stoppedDriftIdentity struct {
	kind              string
	epoch, sequence   uint64
	recordedUnixNanos int64
	reason            string
}

func stoppedDriftCause(state twinrobot.SiteRobotSnapshot) (stoppedDriftIdentity, bool) {
	if d := state.LookDiagnostics; state.LookState == 3 && d != nil && d.DriftStop && d.GuardReason != "" && d.GuardReason == state.LastMotionFailure {
		return stoppedDriftIdentity{"look", d.Epoch, d.CommandSequence, d.RecordedUnixNanos, d.GuardReason}, true
	}
	if d := state.DiscoveryDiagnostics; state.DiscoveryState == 3 && d != nil && d.DriftStop && d.Phase == "stopped" && d.GuardReason != "" && d.GuardReason == state.LastMotionFailure {
		return stoppedDriftIdentity{"discovery", d.Epoch, d.CommandSequence, d.RecordedUnixNanos, d.GuardReason}, true
	}
	return stoppedDriftIdentity{}, false
}

// A drift guard can stop at a new viewpoint. It does not authorize
// another move, but fresh stationary measurements there can still resolve the
// position. This final attempt never confirms alignment or resumes search.
func stoppedDriftViewEligible(state twinrobot.SiteRobotSnapshot, before sitenav.Pose, epoch uint64, input twinrobot.SiteFusionRequest) bool {
	d, typed := stoppedDriftCause(state)
	return !input.GatewayConfirms && !input.PreviewOnly && input.Explore &&
		typed && d.epoch == epoch && d.sequence == state.CommandSequence && state.OdometryEpoch == epoch &&
		!state.MotionRecoveryAllowed &&
		!state.Moving && !state.StopUnconfirmed && !state.Disconnected && !state.OperatorLeaseExpired &&
		state.MeasurementsReady && state.Odometry.Captured.After(before.Captured) &&
		sitenav.DistinctViewpoint(state.Odometry, before)
}

func stationaryStoppedPose(a, b sitenav.Pose) bool {
	// These are the controller's existing post-Stop settling tolerances.
	return a.Position.Distance(b.Position) <= .01 && math.Abs(math.Remainder(a.Yaw-b.Yaw, 2*math.Pi)) <= .015
}

func stoppedViewStatus(session *robotSession) twinrobot.SiteRobotSnapshot {
	if owned, ok := session.robot.(*ownedLocalizationRobot); ok {
		// The owner's ordinary Status renews its heartbeat. A final observation
		// must use only authority kept alive by the caller, not renew it itself.
		return owned.robotControl.Status()
	}
	return session.robot.Status()
}

func stoppedViewActive(ctx context.Context, session *robotSession, root uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	session.searchMu.Lock()
	active := session.searchRoot == root
	session.searchMu.Unlock()
	if !active {
		return errors.New("position search was superseded")
	}
	if owner, ok := session.robot.(interface{ Check() error }); ok {
		return owner.Check()
	}
	return nil
}

func stoppedViewReady(state twinrobot.SiteRobotSnapshot, original twinrobot.SiteRobotSnapshot, sequence uint64, now time.Time) bool {
	d, typed := stoppedDriftCause(state)
	previous, wasTyped := stoppedDriftCause(original)
	return typed && wasTyped && d == previous &&
		state.CommandSequence == sequence && state.LastMotionFailure == original.LastMotionFailure &&
		state.OdometryEpoch == original.OdometryEpoch &&
		!state.Moving && !state.MotionRecoveryAllowed && !state.StopUnconfirmed &&
		!state.Disconnected && !state.OperatorLeaseExpired && state.MeasurementsReady &&
		(state.LatestObservationFault == nil || state.LatestObservationFault.At.UnixNano() <= previous.recordedUnixNanos) &&
		math.Cos(state.Odometry.Roll)*math.Cos(state.Odometry.Pitch) >= .90 &&
		sitenav.Fresh(state.Odometry.Captured, now) && sitenav.Fresh(state.Odometry.Received, now) &&
		sitenav.Fresh(time.Unix(0, state.ScanReceivedUnixNanos), now)
}

// matchStoppedDriftView waits at most five seconds for two distinct stable
// captures, after the normal two-second observation delay. FuseLocalization
// already bounds registration and fences commands/epoch changes while it runs.
func matchStoppedDriftView(ctx context.Context, session *robotSession, root, sequence uint64, input twinrobot.SiteFusionRequest, original twinrobot.SiteRobotSnapshot, before sitenav.Pose) (twinrobot.SiteFusionReport, error) {
	started := time.Now()
	deadline := started.Add(5 * time.Second)
	var stable sitenav.Pose
	var matchedPose sitenav.Pose
	for {
		if err := stoppedViewActive(ctx, session, root); err != nil {
			return twinrobot.SiteFusionReport{}, err
		}
		now := time.Now()
		state := stoppedViewStatus(session)
		if !stoppedViewReady(state, original, original.CommandSequence, now) {
			return twinrobot.SiteFusionReport{}, errors.New("final stationary view lost its fresh observations or Stop fence")
		}
		pose := state.Odometry
		if pose.Captured.After(started) && pose.Received.After(started) && pose.Captured.After(stable.Captured) {
			if stable.Captured.IsZero() || !stationaryStoppedPose(pose, stable) {
				stable = pose
			} else if now.Sub(started) >= 2*time.Second && pose.Captured.Sub(stable.Captured) >= 100*time.Millisecond && state.ScanReceivedUnixNanos > stable.Captured.UnixNano() {
				if !sitenav.DistinctViewpoint(pose, before) {
					return twinrobot.SiteFusionReport{}, errors.New("final stationary pose returned to the previous viewpoint")
				}
				matchedPose = pose
				break
			}
		}
		if !now.Before(deadline) {
			return twinrobot.SiteFusionReport{}, errors.New("final stationary view did not settle with a new pose and scan")
		}
		select {
		case <-ctx.Done():
			return twinrobot.SiteFusionReport{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := stoppedViewActive(ctx, session, root); err != nil {
		return twinrobot.SiteFusionReport{}, err
	}
	input.PreviewOnly, input.Explore, input.GatewayConfirms, input.Visual = true, false, false, nil
	report, err := session.robot.FuseLocalization(sequence, input)
	if err != nil {
		return report, err
	}
	if err := stoppedViewActive(ctx, session, root); err != nil {
		return twinrobot.SiteFusionReport{}, err
	}
	expectedSequence := sequence
	if _, owned := session.robot.(*ownedLocalizationRobot); owned {
		expectedSequence = original.CommandSequence
	}
	state := stoppedViewStatus(session)
	if !stoppedViewReady(state, original, expectedSequence, time.Now()) || !stationaryStoppedPose(state.Odometry, matchedPose) || !sitenav.DistinctViewpoint(state.Odometry, before) {
		return twinrobot.SiteFusionReport{}, errors.New("final stationary match lost its pose, epoch or Stop fence")
	}
	if report.HasUniqueFit() && report.PoseCapturedUnixNanos <= started.UnixNano() {
		return twinrobot.SiteFusionReport{}, errors.New("final stationary match did not use a post-Stop pose")
	}
	// Preserve the guard in both the search status and the report. A candidate
	// here is diagnostic only: there is no auto-confirm or pending operation.
	report.RequestConfirmation, report.ConfirmedFrame = false, ""
	report.Message = fmt.Sprintf("%s Final stationary observation: %s", original.LastMotionFailure, report.Message)
	return report, nil
}
