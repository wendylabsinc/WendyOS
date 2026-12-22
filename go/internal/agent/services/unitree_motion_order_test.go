package services

import (
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func commandFixture(t *testing.T) (*teleopFixtureLink, func(pb.UnitreeCommand, float64) codes.Code) {
	t.Helper()
	link, pairing := pairedTeleopFixture(t)
	service := NewUnitreeRobotService(pairing)
	return link, func(cmd pb.UnitreeCommand, forward float64) codes.Code {
		_, err := service.Command(unitreeTestContext(), &pb.UnitreeCommandRequest{
			Serial: "GO2TEST1", Command: cmd, Forward: forward,
		})
		return status.Code(err)
	}
}

func TestUnitreeFailedStopKeepsOriginalDeadline(t *testing.T) {
	for _, stop := range []pb.UnitreeCommand{
		pb.UnitreeCommand_UNITREE_COMMAND_STOP,
		pb.UnitreeCommand_UNITREE_COMMAND_MOVE, // Zero velocity is also a stop.
		pb.UnitreeCommand_UNITREE_COMMAND_SET_OBSTACLE_AVOIDANCE,
	} {
		t.Run(stop.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				link, send := commandFixture(t)
				if got := send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .1); got != codes.OK {
					t.Fatal(got)
				}
				time.Sleep(teleopMoveLease - time.Millisecond)
				link.failStop = true
				if got := send(stop, 0); got != codes.Unavailable {
					t.Fatalf("stop failed but returned %s", got)
				}
				link.failStop = false
				if got := send(pb.UnitreeCommand_UNITREE_COMMAND_SIT, 0); got != codes.FailedPrecondition {
					t.Fatalf("posture before stop confirmation: %s", got)
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if got := send(pb.UnitreeCommand_UNITREE_COMMAND_SIT, 0); got != codes.OK {
					t.Fatalf("posture after expiry stop: %s", got)
				}
				if calls := link.log(); !sameCalls(calls, []string{"move", "stop", "stop", "sit"}) {
					t.Fatalf("failed stop changed the original deadline or mode: %v", calls)
				}
			})
		})
	}
}

func TestUnitreeStopOvertakesDelayedMove(t *testing.T) {
	for _, expiry := range []bool{false, true} {
		name := "explicit"
		if expiry {
			name = "lease"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				link, send := commandFixture(t)
				want := []string{"stop", "move", "stop"}
				if expiry {
					if got := send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .1); got != codes.OK {
						t.Fatal(got)
					}
					time.Sleep(teleopMoveLease - time.Millisecond)
					want = append([]string{"move"}, want...)
				}
				link.moveDelay = 10 * time.Millisecond
				result := make(chan codes.Code, 1)
				go func() { result <- send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .2) }()
				synctest.Wait()
				if got := send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .3); got != codes.FailedPrecondition {
					t.Fatalf("overlapping move accepted: %s", got)
				}
				if expiry {
					time.Sleep(time.Millisecond)
					synctest.Wait()
				} else if got := send(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0); got != codes.OK {
					t.Fatalf("interrupted move held up stop: %s", got)
				}
				if got := send(pb.UnitreeCommand_UNITREE_COMMAND_SIT, 0); got != codes.FailedPrecondition {
					t.Fatalf("posture while send settling: %s", got)
				}
				if got := <-result; got != codes.Unavailable {
					t.Fatalf("superseded move reported %s", got)
				}
				time.Sleep(teleopMoveLease)
				synctest.Wait()
				if calls := link.log(); !sameCalls(calls, want) {
					t.Fatalf("late move left running or rearmed its lease: %v, want %v", calls, want)
				}
			})
		})
	}
}

func TestUnitreeFailedExpiryRequiresConfirmedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, send := commandFixture(t)
		link.failStop = true
		link.stopDelay = 20 * time.Millisecond
		if got := send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .1); got != codes.OK {
			t.Fatal(got)
		}
		time.Sleep(teleopMoveLease)
		synctest.Wait()
		for _, stage := range []string{"pending", "failed"} {
			if got := send(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .1); got != codes.FailedPrecondition {
				t.Fatalf("move while stopping (%s): %s", stage, got)
			}
			if got := send(pb.UnitreeCommand_UNITREE_COMMAND_SIT, 0); got != codes.FailedPrecondition {
				t.Fatalf("posture while stopping (%s): %s", stage, got)
			}
			time.Sleep(link.stopDelay)
			synctest.Wait()
		}
		link.failStop = false
		if got := send(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0); got != codes.OK {
			t.Fatalf("retry stop: %s", got)
		}
		if got := send(pb.UnitreeCommand_UNITREE_COMMAND_SIT, 0); got != codes.OK {
			t.Fatalf("posture after confirmed stop: %s", got)
		}
		if calls := link.log(); !sameCalls(calls, []string{"move", "stop", "stop", "sit"}) {
			t.Fatalf("unexpected commands: %v", calls)
		}
	})
}
