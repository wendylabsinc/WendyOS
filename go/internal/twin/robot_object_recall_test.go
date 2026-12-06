package twin

import (
	"context"
	"math"
	"testing"
	"testing/synctest"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestChatSearchRecallsRoomSightingAfterRestart(t *testing.T) {
	for _, mode := range []string{"available", "blocked", "blocked turn", "another room", "gone"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				directory := t.TempDir()
				store, err := NewStore(directory)
				if err != nil {
					t.Fatal(err)
				}
				room := saveLocalizeTestRoom(t, store, "Office", false)
				frame := room.Site.ID + "/" + room.Site.ModelRevision
				latest := RoomObject{X: 3, Z: .5, SeenUnix: 5, SeenNanos: 2}
				if err := store.SaveObject(frame, "blue chair", latest); err != nil {
					t.Fatal(err)
				}
				if err := store.SaveObject(frame, "blue chair", RoomObject{X: 9, SeenUnix: 5, SeenNanos: 1}); err != nil {
					t.Fatal(err)
				}
				store, err = NewStore(directory)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "another room" {
					room = saveLocalizeTestRoom(t, store, "Other", false)
					frame = room.Site.ID + "/" + room.Site.ModelRevision
				}
				state := twinrobot.SiteRobotSnapshot{Aligned: true, Pose: true, Frame: frame}
				owner := &objectSearchTestOwner{state: state, recallBlocked: mode == "blocked"}
				seenAt := 2
				switch mode {
				case "blocked turn":
					owner.state.Yaw = math.Pi
					owner.lookFault = twinrobot.ErrDiscoveryBlocked
					seenAt = 3
				case "gone":
					seenAt = 0
				}
				session := &robotSession{serial: "go2", robot: &setupTestRobot{state: state}}
				server := &Server{Store: store, Context: t.Context(), observers: map[string]*robotSession{"go2": session}}
				q := robotCommandRequest{Serial: "go2", Action: "find_active", Query: "The Blue Chair", RequestID: "repeat-search"}
				result, launch := server.prepareActiveObjectSearchUsing(t.Context(), session, q, &objectSearchTestVision{seenAt: seenAt}, func(context.Context, robotControl) (activeObjectOwner, error) { return owner, nil })
				if launch == nil {
					t.Fatal(result)
				}
				launch()
				result = awaitObjectResult(t, server, session.activeObject, true)
				if mode == "gone" {
					if result.State != "failed" || result.ObjectSearch.Seen || result.ObjectSearch.Navigable || owner.moves != 3 || owner.turns != 6 {
						t.Fatalf("recalled location did not require fresh detection or respect motion limits: %+v", result)
					}
					return
				}
				if result.State != "completed" || result.ObjectSearch.Views != seenAt || !result.ObjectSearch.Seen || result.ObjectSearch.Navigable || owner.moves != 1 {
					t.Fatalf("unexpected search result %+v, %d moves", result, owner.moves)
				}
				if mode == "another room" || mode == "blocked turn" {
					if owner.recallFrame != "" {
						t.Fatal("should have fallen back to ordinary exploration")
					}
				} else if owner.recallFrame != frame || owner.recallX != latest.X || owner.recallZ != latest.Z {
					t.Fatalf("wrong recalled sighting: %s (%v, %v)", owner.recallFrame, owner.recallX, owner.recallZ)
				}
			})
		})
	}
}

func TestRememberedSearchBearingUsesSiteZAndCurrentHeading(t *testing.T) {
	hint := objectSearchHint{frame: "a", place: RoomObject{Z: 2}}
	state := twinrobot.SiteRobotSnapshot{Aligned: true, Pose: true, Frame: "a"}
	if turn, ok := hint.next(state); !ok || turn != -1 {
		t.Fatal("expected right turn", turn, ok)
	}
	state.Yaw = -math.Pi / 2
	if turn, ok := hint.next(state); !ok || turn != 0 {
		t.Fatal("should choose a viewpoint ahead", turn, ok)
	}
	state.Z = 1.1
	if _, ok := hint.next(state); ok {
		t.Fatal("kept approaching a nearby location after a camera miss")
	}
	state.Z, state.Frame = 0, "b"
	if _, ok := hint.next(state); ok {
		t.Fatal("followed a hint after losing its frame")
	}
}
