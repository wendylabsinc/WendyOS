package twinrobot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func startWalkCommand(t *testing.T, r *SiteRobot, action string, distance float64) (<-chan CommandResult, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	done := make(chan CommandResult, 1)
	go func() { done <- r.ExecuteCommand(ctx, Command{Action: action, DistanceMeters: distance}) }()
	awaitCommand(t, r)
	return done, cancel
}

func TestCommandForwardMeasuredCompletionWithoutAlignment(t *testing.T) {
	for _, distance := range []float64{.1, 1, 2} {
		t.Run(fmt.Sprint(distance), func(t *testing.T) {
			r, commands := readySiteRobot()
			r.frame, r.poseEpoch = "", 7
			r.observed.Pose.Yaw = .15
			r.discoveryHistory = discoveryHistory{root: 10, epoch: 4, starts: 2, visited: []sitenav.Point{{X: -1}}}
			done, _ := startWalkCommand(t, r, "forward", distance)
			r.mu.Lock()
			for i := 0; i <= 10 && r.moving; i++ {
				now := time.Now()
				r.observed.Pose.Received, r.observed.CloudAt = now, now
				progress := distance * float64(i) / 10
				r.observed.Pose.Position = sitenav.Point{X: math.Cos(.15) * progress, Y: math.Sin(.15) * progress}
				r.stepLocked(now)
			}
			r.mu.Unlock()
			got := <-done
			if got.State != "completed" || got.Snapshot.Moving || got.Snapshot.Aligned || r.message != "Forward distance reached." {
				t.Fatalf("%+v", got)
			}
			if r.discoveryHistory.root != 10 || r.discoveryHistory.starts != 2 || len(r.discoveryHistory.visited) != 1 {
				t.Fatal("relative movement corrupted discovery history")
			}
			for i, command := range commands.commands {
				if i == len(commands.commands)-1 {
					if command.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatal("no acknowledged arrival stop")
					}
				} else if command.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || command.Yaw != 0 || command.Lateral != 0 || command.Forward != sitenav.WalkingSpeed {
					t.Fatalf("unexpected relative command: %+v", command)
				}
			}
		})
	}
}

func TestCommandWalkRejectsInvalidDistance(t *testing.T) {
	for _, action := range []string{"forward", "backward", "left", "right"} {
		for _, distance := range []float64{0, -.1, .099, 2.001, math.NaN(), math.Inf(1)} {
			r, commands := readySiteRobot()
			got := r.ExecuteCommand(context.Background(), Command{Action: action, DistanceMeters: distance})
			if got.State != "rejected" || len(commands.commands) != 0 {
				t.Fatalf("%s accepted distance %v: %+v", action, distance, got)
			}
		}
	}
}

func TestCommandForwardRejectsUnsafeStart(t *testing.T) {
	for _, fault := range []string{"pose", "scan", "obstacle", "floor", "stopping-horizon"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.allowUnobservedFloor = true // This policy never applies to relative forward goals.
			distance := 1.0
			switch fault {
			case "pose":
				r.observed.Pose.Received = time.Now().Add(-time.Second)
			case "scan":
				r.observed.CloudAt = time.Now().Add(-time.Second)
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 12, Y: 0}] = true
			case "floor":
				delete(r.observed.Grid.Floor, sitenav.Cell{X: 12, Y: 0})
			case "stopping-horizon":
				distance = .1
				r.observed.Grid.Obstacles[sitenav.Cell{X: 12, Y: 0}] = true
			}
			got := r.ExecuteCommand(context.Background(), Command{Action: "forward", DistanceMeters: distance})
			if got.State != "rejected" || len(commands.commands) != 0 {
				t.Fatalf("unsafe start: %+v", got)
			}
		})
	}
}

func TestCommandForwardFaultsStopWithoutAnotherMove(t *testing.T) {
	for _, fault := range []string{"pose", "scan", "drift", "yaw", "wrong-way", "overshoot", "obstacle", "floor", "epoch", "no-progress", "timeout", "stop-failed"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			done, _ := startWalkCommand(t, r, "forward", 1)
			r.mu.Lock()
			now := time.Now()
			switch fault {
			case "pose":
				r.observed.Pose.Received = now.Add(-time.Second)
			case "scan":
				r.observed.CloudAt = now.Add(-time.Second)
			case "drift":
				r.observed.Pose.Position.Y = .07
			case "yaw":
				r.observed.Pose.Yaw = .11
			case "wrong-way":
				r.observed.Pose.Position.X = -.06
			case "overshoot":
				r.observed.Pose.Position.X = 1.11
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 9, Y: 0}] = true
			case "floor":
				delete(r.observed.Grid.Floor, sitenav.Cell{X: 9, Y: 0})
			case "epoch":
				r.poseEpoch++
			case "no-progress":
				r.discoveryMove.progressAt = now.Add(-3 * time.Second)
			case "timeout":
				r.started = now.Add(-13 * time.Second)
			case "stop-failed":
				commands.stopError = errors.New("lost acknowledgement")
				r.observed.Pose.Position.X = 1
			}
			r.stepLocked(now)
			r.mu.Unlock()
			got := <-done
			if got.State != "failed" || got.Snapshot.Moving || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("fault did not stop: %+v; commands: %+v", got, commands.commands)
			}
			if fault == "stop-failed" && got.Snapshot.ControlWarning == "" {
				t.Fatal("lost stop acknowledgement failure")
			}
		})
	}
}

func TestCommandForwardCancelAndManualStop(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint(manual), func(t *testing.T) {
			r, commands := readySiteRobot()
			done, cancel := startWalkCommand(t, r, "forward", 1)
			want := "canceled"
			if manual {
				r.Stop(5)
				want = "superseded"
			} else {
				cancel()
			}
			got := <-done
			if got.State != want || got.Snapshot.Moving || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("%+v; commands: %+v", got, commands.commands)
			}
		})
	}
}

func TestCommandForwardMovementAcknowledgementFailureStops(t *testing.T) {
	r, commands := readySiteRobot()
	done, _ := startWalkCommand(t, r, "forward", 1)
	r.mu.Lock()
	commands.moveError = errors.New("movement acknowledgement lost")
	r.stepLocked(time.Now())
	r.mu.Unlock()
	got := <-done
	if got.State != "failed" || got.Snapshot.Moving || len(commands.commands) != 2 ||
		commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE ||
		commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatalf("movement failure did not stop: %+v; commands: %+v", got, commands.commands)
	}
}

func TestCommandBackwardCompletesOnlyAtMeasuredDistance(t *testing.T) {
	for _, distance := range []float64{.1, .5, 1, 2} {
		t.Run(fmt.Sprint(distance), func(t *testing.T) {
			r, commands := readySiteRobot()
			r.frame = ""
			// Face away from the long measured corridor in the test grid.
			yaw := math.Pi - .15
			r.observed.Pose.Yaw = yaw
			done, _ := startWalkCommand(t, r, "backward", distance)
			r.mu.Lock()
			for _, fraction := range []float64{0, .5, 1} {
				now := time.Now()
				p := &r.observed.Pose
				p.Position = sitenav.Point{X: -math.Cos(yaw) * distance * fraction, Y: -math.Sin(yaw) * distance * fraction}
				p.Captured, p.Received, r.observed.CloudAt = now, now, now
				r.stepLocked(now)
			}
			r.mu.Unlock()
			got := <-done
			if got.State != "completed" || got.Snapshot.Moving || r.message != "Backward distance reached." {
				t.Fatalf("reverse goal: %s %s", got.State, got.Message)
			}
			if len(commands.commands) != 3 || commands.commands[2].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("expected two MOVE commands then STOP, got %v", commands.commands)
			}
			for _, cmd := range commands.commands[:2] {
				if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Forward != backtrackSpeed || cmd.Yaw != 0 || cmd.Lateral != 0 {
					t.Fatalf("wrong reverse command: %+v", cmd)
				}
			}
			if len(r.discoveryHistory.visited) != 0 || len(r.approachTrail.points) != 0 {
				t.Fatal("direct reverse walk changed the forward approach history")
			}
		})
	}
}

func TestCommandBackwardChecksRearSweepAndStoppingRoom(t *testing.T) {
	for _, fault := range []string{"missing floor", "occupied", "new rear obstacle", "new floor gap", "wrong direction", "stop unacknowledged"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.allowUnobservedFloor = true
			r.underBodyAllowance = true
			// Beyond the requested 10 cm, under a rear corner of the braking envelope.
			rear := sitenav.Cell{X: -10, Y: 2}
			switch fault {
			case "missing floor":
				delete(r.observed.Grid.Floor, rear)
			case "occupied":
				r.observed.Grid.Obstacles[rear] = true
			}
			if fault == "missing floor" || fault == "occupied" {
				got := r.ExecuteCommand(context.Background(), Command{Action: "backward", DistanceMeters: .1})
				if got.State != "rejected" || len(commands.commands) != 0 {
					t.Fatalf("accepted unsafe reverse start: %s, %v", got.State, commands.commands)
				}
				return
			}
			done, _ := startWalkCommand(t, r, "backward", .5)
			r.mu.Lock()
			r.stepLocked(time.Now())
			switch fault {
			case "new rear obstacle":
				r.observed.Grid.Obstacles[rear] = true
			case "new floor gap":
				delete(r.observed.Grid.Floor, rear)
			case "wrong direction":
				r.observed.Pose.Position.X = .06
			case "stop unacknowledged":
				commands.stopError = errors.New("lost Stop acknowledgement")
				r.observed.Pose.Position.X = -.5
			}
			r.stepLocked(time.Now())
			r.mu.Unlock()
			got := <-done
			if got.State != "failed" || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("unsafe reverse continued: %s %s %v", got.State, got.Message, commands.commands)
			}
		})
	}
}

func TestDriveFloorGapAllowsOnePositionSearchUnderOriginalOwner(t *testing.T) {
	for _, mode := range []string{"drive", "walk only", "obstacle", "desktop stop", "chat stop", "epoch change"} {
		t.Run(mode, func(t *testing.T) {
			r, commands := readySiteRobot()
			// Reproduce the drive panel's gap 2 cm ahead and 27 cm right.
			r.observed.Pose.Position = sitenav.Point{X: .03, Y: .02}
			cell := sitenav.Cell{X: 0, Y: -3}
			delete(r.observed.Grid.Floor, cell)
			if mode == "obstacle" {
				r.observed.Grid.Obstacles[cell] = true
			}
			step := Command{Action: "forward", DistanceMeters: .25, LocalizeOnFloorGap: mode != "walk only"}
			result := r.ExecuteCommand(t.Context(), step)
			if result.State != "rejected" || len(commands.commands) != 0 {
				t.Fatalf("unsafe step admitted: %+v", result)
			}
			start := result.BeginFloorGapLocalization
			if mode == "walk only" || mode == "obstacle" {
				if start != nil {
					t.Fatal("unexpected localization permission")
				}
				return
			}
			if start == nil {
				t.Fatal("missing floor did not allow localization")
			}
			switch mode {
			case "desktop stop":
				r.Stop(5)
			case "chat stop":
				r.ExecuteCommand(t.Context(), Command{Action: "stop"})
			case "epoch change":
				r.poseEpoch++
			}
			owner, err := start(t.Context())
			if mode != "drive" {
				if !errors.Is(err, ErrLocalizationSearchSuperseded) {
					t.Fatalf("expected superseded owner, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			owner.Close()
			if _, err := start(t.Context()); !errors.Is(err, ErrLocalizationSearchSuperseded) {
				t.Fatalf("started the same fallback twice: %v", err)
			}
		})
	}
}

func TestCommandSidestep(t *testing.T) {
	for _, tc := range []struct {
		action            string
		side              int
		distance, settled float64
		state             string
	}{
		{"right", -1, .5, .5, "completed"},
		{"left", 1, .1, .1, "completed"},
		{"right", -1, 2, 2, "completed"},
		{"left", 1, .5, .58, "completed"},
		{"left", 1, .5, .61, "failed"},
	} {
		t.Run(fmt.Sprintf("%s-%g-%g", tc.action, tc.distance, tc.settled), func(t *testing.T) {
			yaw := -float64(tc.side)*math.Pi/2 + .1
			r, commands := readySiteRobot()
			r.observed.Pose.Yaw = yaw
			r.frame = ""
			done, _ := startWalkCommand(t, r, tc.action, tc.distance)
			r.mu.Lock()
			now := time.Now()
			for _, progress := range []float64{0, tc.distance / 2, tc.distance, tc.settled, tc.settled} {
				p := &r.observed.Pose
				p.Position = sitenav.Point{X: -math.Sin(yaw) * float64(tc.side) * progress, Y: math.Cos(yaw) * float64(tc.side) * progress}
				p.Captured, p.Received, r.observed.CloudAt, r.heartbeat = now, now, now, now
				r.stepLocked(now)
				now = now.Add(120 * time.Millisecond)
			}
			r.mu.Unlock()
			got := <-done
			if got.State != tc.state || r.moving || len(commands.commands) < 4 || len(r.discoveryHistory.visited) != 0 || r.discoveryHistory.leftViewpoint {
				t.Fatalf("unexpected result %s: %s, commands %v", got.State, got.Message, commands.commands)
			}
			for i, cmd := range commands.commands {
				if i < 2 {
					if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Forward != 0 || cmd.Yaw != 0 || cmd.Lateral != float64(tc.side)*discoveryLateralSpeed {
						t.Fatalf("unexpected sidestep command: %v", cmd)
					}
				} else if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("moved after reaching target: %v", cmd)
				}
			}
		})
	}
}

func TestCommandSidestepBlockedSide(t *testing.T) {
	for _, active := range []bool{false, true} {
		r, commands := readySiteRobot()
		block := func() { delete(r.observed.Grid.Floor, sitenav.Cell{X: 2, Y: -8}) }
		if !active {
			block()
			got := r.ExecuteCommand(context.Background(), Command{Action: "right", DistanceMeters: .5})
			if got.State != "rejected" || len(commands.commands) != 0 {
				t.Fatalf("accepted unobserved floor: %s %v", got.State, commands.commands)
			}
			continue
		}
		done, _ := startWalkCommand(t, r, "right", .5)
		r.mu.Lock()
		r.stepLocked(time.Now())
		block()
		r.stepLocked(time.Now())
		r.mu.Unlock()
		if got := <-done; got.State != "failed" || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatalf("continued after loss of floor: %s %v", got.State, commands.commands)
		}
	}
}
