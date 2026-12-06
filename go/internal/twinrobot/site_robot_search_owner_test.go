package twinrobot

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestSearchTurnRateForScanAndViewpoint(t *testing.T) {
	for _, movement := range []string{"scan", "viewpoint"} {
		t.Run(movement, func(t *testing.T) {
			r, commands := readySiteRobot()
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if movement == "viewpoint" {
				r.observed.Grid.Obstacles[sitenav.Cell{X: 6}] = true
				err = owner.DiscoveryStep(1)
			} else {
				err = owner.Look(1, 1)
			}
			if err != nil {
				t.Fatal(err)
			}
			r.stepLocked(time.Now())
			if len(commands.commands) != 1 {
				t.Fatal(commands.commands)
			}
			cmd := commands.commands[0]
			if math.Abs(cmd.Yaw) != searchTurnSpeed || cmd.Forward != 0 || cmd.Lateral != 0 || !unitree.ValidMotion(cmd.Forward, cmd.Lateral, cmd.Yaw) {
				t.Fatalf("unexpected turn command: %v", cmd)
			}
		})
	}
}

func TestLocalizationTurnExpandsStoppingSweep(t *testing.T) {
	if math.Abs(turnClearanceAngle(lookSpeed)-sitenav.TurnStoppingAngle) > 1e-12 || turnClearanceAngle(searchTurnSpeed) != 1.05 {
		t.Fatal("turning clearance must cover the MOVE lease, braking and tolerance")
	}
	r, commands := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	grid := r.observed.Grid
	// At this cell only the extra 0.28 rad of stopping arc intersects the hazard.
	hazard := sitenav.Cell{X: -4, Y: 2}
	grid.Obstacles[hazard] = true
	if !grid.Turn(sitenav.Point{}, 0, lookAngle+lookStopMargin) {
		t.Fatal("hazard fixture blocks the original stopping arc")
	}
	if err := owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if len(commands.commands) != 1 || commands.commands[0].Yaw != 1.0 || r.lookTurn.targetYaw >= lookAngle || r.lookTurn.targetYaw <= 0 {
		t.Fatal("expected a shortened turn at 1 rad/s", commands.commands)
	}
	r.observed.Pose.Yaw = r.lookTurn.targetYaw
	r.stepLocked(time.Now())
	if r.moving || r.lookState != 2 {
		t.Fatal("shortened turn did not stop at its target")
	}
	r.observed.Pose.Yaw = 0
	commands.commands = nil
	delete(grid.Obstacles, hazard)
	if err := owner.Look(2, 1); err != nil {
		t.Fatal(err)
	}
	grid.Obstacles[hazard] = true
	r.stepLocked(time.Now())
	if r.moving || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("turn ignored newly occupied stopping arc", commands.commands)
	}
}

func TestLocalizationFitsLookToLiveClearance(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		hazard                 sitenav.Cell
		offset                 float64
		direction, wantDegrees int
		missingFloor           bool
	}{
		{"partial left", sitenav.Cell{X: -3, Y: 2}, 0, 0, 36, false},
		{"partial right", sitenav.Cell{X: 1, Y: 3}, 0, 0, -17, false},
		{"partial observed floor", sitenav.Cell{X: 1, Y: 3}, 0, 0, -17, true},
		{"14 degree turn", sitenav.Cell{X: 1, Y: 4}, .035, 0, -14, false},
		{"requested side blocked", sitenav.Cell{X: 1, Y: 3}, 0, 1, 0, false},
		{"both sides blocked", sitenav.Cell{}, 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.observed.Pose.Position = sitenav.Point{X: tc.offset, Y: tc.offset}
			grid := r.observed.Grid
			if tc.missingFloor {
				delete(grid.Floor, tc.hazard)
			} else {
				grid.Obstacles[tc.hazard] = true
			}
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			err = owner.Look(1, tc.direction)
			if tc.wantDegrees == 0 {
				if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
					t.Fatal("blocked turn started", err, commands.commands)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := float64(tc.wantDegrees) * math.Pi / 180
			if math.Abs(r.lookTurn.targetYaw-want) > 1e-9 {
				t.Fatalf("selected %.1f°, want %d°", r.lookTurn.targetYaw*180/math.Pi, tc.wantDegrees)
			}
			for _, fraction := range []float64{0, .3, .6, .85} {
				r.observed.Pose.Yaw = want * fraction
				r.stepLocked(time.Now())
				cmd := commands.commands[len(commands.commands)-1]
				if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Yaw != math.Copysign(1.0, want) {
					t.Fatal("partial turn interrupted", cmd, r.message)
				}
			}
			r.observed.Pose.Yaw = want
			r.stepLocked(time.Now())
			if r.moving || r.lookState != 2 || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal("partial turn did not stop at its selected angle", r.message)
			}
			delete(grid.Obstacles, tc.hazard)
			grid.Floor[tc.hazard] = true
			if err := owner.Look(2, 0); err != nil {
				t.Fatal(err)
			}
			if math.Abs(r.lookTurn.targetYaw-want-lookAngle) > 1e-9 || r.lookTurn.speed != searchTurnSpeed {
				t.Fatal("next turn did not use the newly clear sweep", r.lookTurn)
			}
		})
	}
}

func TestLocalizationSearchOwnerPreservesDesktopSequenceAndNewerMovement(t *testing.T) {
	r, commands := readySiteRobot()
	r.commandSequence = 7000000
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if r.commandSequence != 7000000 {
		t.Fatal("internal search advanced desktop sequence")
	}
	r.Stop(7000001)
	if err := r.Look(7000002, -1); err != nil {
		t.Fatal("next desktop order was blocked by internal sequence", err)
	}
	count := len(commands.commands)
	heartbeat := r.heartbeat
	if status := owner.Status(); !status.Disconnected {
		t.Fatal("superseded search did not become terminal")
	}
	if r.heartbeat != heartbeat {
		t.Fatal("old owner renewed the new operator's lease")
	}
	owner.Stop(math.MaxUint64)
	owner.Close()
	if len(commands.commands) != count || !r.moving || r.commandSequence != 7000002 || r.intentActive {
		t.Fatal("old cleanup stopped or poisoned the new desktop command")
	}
	if err := owner.Look(2, 1); err == nil {
		t.Fatal("closed search started another turn")
	}
}

func TestLocalizationSearchOwnerCancellationStopsWithoutPolling(t *testing.T) {
	r, commands := readySiteRobot()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner, err := r.BeginLocalizationSearch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		r.mu.Lock()
		closed, moving, active := owner.closed, r.moving, r.intentActive
		count := len(commands.commands)
		last := commands.commands[count-1].Command
		r.mu.Unlock()
		if closed {
			if moving || active || count != 2 || last != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal("cancel did not stop exactly the owned movement")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("canceled owner did not stop")
		}
		time.Sleep(time.Millisecond)
	}
	if !errors.Is(owner.Check(), context.Canceled) {
		t.Fatal("canceled search still passed ownership check")
	}
}

func TestLocalizationSearchOwnerCannotStopNewChatGeneration(t *testing.T) {
	r, commands := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	if result := r.ExecuteCommand(context.Background(), Command{Action: "stop"}); result.State != "completed" {
		t.Fatal(result)
	}
	// Represent the new owner's reservation without reaching any motor API.
	r.mu.Lock()
	r.intentGeneration++
	r.intentActive = true
	count := len(commands.commands)
	r.mu.Unlock()
	owner.Stop(999999)
	if !r.intentActive || len(commands.commands) != count {
		t.Fatal("old cleanup changed a new chat generation")
	}
}

func TestLocalizationSearchOwnerHeartbeatCannotReviveExpiredMotion(t *testing.T) {
	r, commands := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.heartbeat = time.Now().Add(-300 * time.Millisecond)
	old := r.heartbeat
	_ = r.Status()
	if r.heartbeat != old {
		t.Fatal("ordinary status started renewing lease")
	}
	if status := owner.Status(); !status.Moving || !r.heartbeat.After(old) {
		t.Fatal("live owner heartbeat did not renew its own lease")
	}
	r.heartbeat = time.Now().Add(-time.Second)
	status := owner.Status()
	if status.Moving || status.LookState != 3 || status.MotionRecoveryAllowed || !strings.Contains(status.Message, "map is no longer active") || len(commands.commands) != 1 {
		t.Fatalf("expired motion lease was revived: %+v", status)
	}
}

func TestLocalizationSearchOwnerKeepsFreshnessAndEpochGuards(t *testing.T) {
	for _, fault := range []string{"old pose", "old scan", "epoch", "stop unconfirmed", "already moving", "active chat"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			if fault == "already moving" {
				r.moving = true
			}
			if fault == "active chat" {
				r.intentActive = true
			}
			owner, err := r.BeginLocalizationSearch(context.Background())
			if fault == "already moving" || fault == "active chat" {
				if err == nil || len(commands.commands) != 0 {
					t.Fatal("search took existing ownership")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			switch fault {
			case "old pose":
				r.observed.Pose.Received = time.Now().Add(-time.Second)
			case "old scan":
				r.observed.CloudAt = time.Now().Add(-time.Second)
			case "epoch":
				r.poseEpoch++
			case "stop unconfirmed":
				r.stopUnconfirmed = true
			}
			if err := owner.Look(1, 1); err == nil || r.moving || len(commands.commands) != 0 {
				t.Fatal("search bypassed a controller guard")
			}
		})
	}
}

func TestLocalizationSearchOwnerMatchesAndConfirmsWithoutSequenceInflation(t *testing.T) {
	input, cloud := passiveLocalizationFixture(false)
	r, commands := readySiteRobot()
	r.commandSequence = 7000000
	r.frame = ""
	r.observed.Surfaces = cloud
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				r.mu.Lock()
				r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
				r.mu.Unlock()
			}
		}
	}()
	defer func() { cancel(); <-done }()
	owner, err := r.BeginLocalizationSearch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	report, err := owner.FuseLocalization(123, input)
	if err != nil || len(report.Candidates) != 1 {
		t.Fatalf("owned matching failed: %v %+v", err, report)
	}
	if err := owner.ConfirmLocalization(124, 123, input.Frame, 0); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	status := r.Status()
	if !status.Aligned || status.Frame != input.Frame || r.commandSequence != 7000000 || r.intentActive || len(commands.commands) != 0 {
		t.Fatalf("owned confirmation altered control counter or issued commands: %+v", status)
	}
	r.Stop(7000001)
	if r.commandSequence != 7000001 {
		t.Fatal("normal next desktop command was poisoned")
	}
}

func TestLocalizationSearchOwnerDiscoveryRetainsBoundedHistory(t *testing.T) {
	r, _ := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.DiscoveryStep(1); err != nil {
		t.Fatal(err)
	}
	if r.discoveryHistory.root != owner.generation || r.discoveryHistory.starts != 1 || r.commandSequence != 0 {
		t.Fatal("logical search root escaped into controller ownership")
	}
	r.mu.Lock()
	_ = r.stopLocked()
	r.discoveryHistory.starts = 3
	r.mu.Unlock()
	if err := owner.DiscoveryStep(2); !errors.Is(err, ErrDiscoveryBlocked) {
		t.Fatal("search bypassed viewpoint movement cap", err)
	}
}

// Compare adaptive selection with an exhaustive scan at one-degree resolution.
// The grid uses a different set of angular samples for each candidate sweep.
func FuzzLocalizationTurnClearance(f *testing.F) {
	f.Add(int16(0), uint8(0), uint8(0), int8(-3), int8(2), int8(0), false)
	f.Add(int16(179), uint8(35), uint8(35), int8(1), int8(4), int8(-1), true)
	f.Add(int16(-179), uint8(99), uint8(1), int8(-2), int8(-3), int8(1), true)
	// 30° and 60° are blocked on both sides, but the 59° right sweep clears.
	f.Add(int16(-58), uint8(26), uint8(31), int8(-2), int8(4), int8(0), false)
	f.Fuzz(func(t *testing.T, yaw int16, offX, offY uint8, hazardX, hazardY, preference int8, missingFloor bool) {
		p := sitenav.Pose{
			Position: sitenav.Point{X: float64(offX%100) / 1000, Y: float64(offY%100) / 1000},
			Yaw:      float64(yaw%360) * math.Pi / 180,
		}
		g := sitenav.Grid{Floor: map[sitenav.Cell]bool{}, Obstacles: map[sitenav.Cell]bool{}}
		for x := -6; x <= 6; x++ {
			for y := -6; y <= 6; y++ {
				g.Floor[sitenav.Cell{X: x, Y: y}] = true
			}
		}
		cell := sitenav.Cell{X: int(hazardX % 6), Y: int(hazardY % 6)}
		if missingFloor {
			delete(g.Floor, cell)
		} else {
			g.Obstacles[cell] = true
		}
		direction := int(preference % 2)
		side, angle := fitSearchLook(g, p, direction, searchTurnSpeed)
		degreesSelected := angle * 180 / math.Pi
		braking := turnClearanceAngle(searchTurnSpeed)
		if side != 0 && ((side != 1 && side != -1) || (direction != 0 && side != direction) || degreesSelected < minSearchLookDegrees-1e-9 || degreesSelected > 60+1e-9 ||
			!g.Turn(p.Position, p.Yaw, p.Yaw+float64(side)*(angle+braking))) {
			t.Fatalf("invalid selected turn: direction %d, angle %.2f°", side, angle*180/math.Pi)
		}
		if side == 0 && angle != 0 {
			t.Fatal("angle without direction", angle)
		}
		for degrees := 60; degrees >= minSearchLookDegrees && float64(degrees) > degreesSelected+1e-9; degrees-- {
			sweep := float64(degrees)*(math.Pi/180) + braking
			for _, sign := range []int{-1, 1} {
				if (direction == 0 || sign == direction) && g.Turn(p.Position, p.Yaw, p.Yaw+float64(sign)*sweep) {
					t.Fatalf("selected %.1f° in direction %d despite clear %d° in direction %d", angle*180/math.Pi, side, degrees, sign)
				}
			}
		}
	})
}

func TestInterruptedAutomaticLookRetriesOtherClearSide(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.Pose.Yaw = math.Pi - .04
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Look(1, 0); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	// Cross the odometry wrap by five degrees, then obstruct the sweep.
	r.observed.Pose.Yaw = math.Remainder(r.observed.Pose.Yaw+5*math.Pi/180, 2*math.Pi)
	r.observed.Pose.Captured = r.observed.Pose.Captured.Add(time.Millisecond)
	hazard := sitenav.Cell{}
	r.observed.Grid.Obstacles[hazard] = true
	r.stepLocked(time.Now())
	m := owner.TurnMeasurements()[0]
	if m.MeasuredDegrees == nil || math.Abs(*m.MeasuredDegrees-5) > 1e-6 || math.Abs(m.RequestedDegrees-60) > 1e-6 || m.Rate != 1 || m.MoveCommands != 1 || m.Blocker == nil || m.Blocker.Occupied == nil || m.StopReason == "" || r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatalf("stopped turn: %+v", m)
	}
	if err := owner.Look(2, 0); !errors.Is(err, ErrDiscoveryBlocked) {
		t.Fatalf("retry during obstruction: %v", err)
	}
	delete(r.observed.Grid.Obstacles, hazard)
	if err := owner.Look(3, 0); err != nil {
		t.Fatal(err)
	}
	retry := owner.TurnMeasurements()[1]
	if retry.Rate != -1 || retry.MeasuredDegrees != nil {
		t.Fatalf("retry %+v", retry)
	}
}

func TestSurveyScanUsesOneOdometryOriginAndStopsOnReset(t *testing.T) {
	r, _ := readySiteRobot()
	r.observed.CloudReceived = time.Now()
	r.observed.Pose.Position = sitenav.Point{X: 7, Y: 3}
	r.observed.FloorHeight = 1
	r.observed.LocalNavigationSamples = []sitenav.Vertex{{X: 8, Y: 3, Z: 1.25}}
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	_, v, err := owner.SurveyScan(time.Time{})
	if err != nil || len(v) != 1 || v[0] != (sitenav.Vertex{X: 1, Y: .25}) {
		t.Fatal(v, err)
	}
	if _, _, err := owner.SurveyScan(r.observed.CloudReceived); !errors.Is(err, ErrObservationUnavailable) {
		t.Fatal(err)
	}
	r.observed.Pose.Position.X++
	_, v, err = owner.SurveyScan(time.Time{})
	if err != nil || len(v) != 1 || v[0].X != 1 {
		t.Fatal(v, err)
	}
	r.poseEpoch++
	if _, _, err := owner.SurveyScan(time.Time{}); !errors.Is(err, ErrLocalizationSearchSuperseded) {
		t.Fatal(err)
	}
}
