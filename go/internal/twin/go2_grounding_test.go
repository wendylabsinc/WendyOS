package twin

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestGo2GroundingSelectionAndMaskBoxes(t *testing.T) {
	// Keep the pathname within the macOS Unix socket limit.
	socket := filepath.Join(t.TempDir(), "g")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.URL.Query().Get("query") != "blue chair" || string(data) != "current frame" {
			t.Error("incorrect camera input")
		}
		io.WriteString(w, `{"objects":[{"label":"blue chair","box":[100,200,400,800]},{"label":"blue chair","box":[700,200,900,800]}]}`)
	})}
	go server.Serve(listener)
	defer server.Close()
	model, err := selectGo2ObjectVision(t.Context(), nil, "", socket)
	if err != nil || model.model != groundingModel || model.source != "go2_onboard_camera_dino_sam3" {
		t.Fatalf("default detector: %+v, %v", model, err)
	}
	_, seen, err := model.activeObjectVision.locate(context.Background(), []byte("current frame"), "The Blue Chair")
	var multi multipleObjectMatches
	if seen || !errors.As(err, &multi) || len(multi) != 2 || multi[1][0] != .7 {
		t.Fatalf("ambiguous detection: %v %v %v", seen, multi, err)
	}
	if _, err := selectGo2ObjectVision(t.Context(), nil, groundingModel, socket+".missing"); err == nil {
		t.Fatal("pinned detector silently fell back")
	}
	if _, _, err := parseGroundingForLabel(`{"objects":[{"label":"cabinet","box":[100,200,400,800]}]}`, "blue chair"); err == nil {
		t.Fatal("accepted mismatched semantic label")
	}
}

func TestRelativeSightingRequiresCurrentRoomAndPose(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	room := saveLocalizeTestRoom(t, store, "Office", false)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	if err := store.SaveObject(frame, "blue chair", RoomObject{X: 1, Z: 1, SeenUnix: 42}); err != nil {
		t.Fatal(err)
	}
	s := Server{Store: store}
	state := twinrobot.SiteRobotSnapshot{Frame: frame, X: 1, Z: -1, Yaw: math.Pi / 2, Pose: true, Aligned: true, IdleMeasurementsReady: true}
	last := s.relativeSighting(state, "The blue chair")
	if last == nil || last.DistanceMeters != 2 || math.Abs(last.BearingDegrees) != 180 || last.SeenAt.Unix() != 42 {
		t.Fatal(last)
	}
	for _, change := range []func(*twinrobot.SiteRobotSnapshot){
		func(s *twinrobot.SiteRobotSnapshot) { s.Frame = "other" },
		func(s *twinrobot.SiteRobotSnapshot) { s.Aligned = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.IdleMeasurementsReady = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.Moving = true },
		func(s *twinrobot.SiteRobotSnapshot) { s.Disconnected = true },
	} {
		st := state
		change(&st)
		if got := s.relativeSighting(st, "blue chair"); got != nil {
			t.Fatal("stale location", got)
		}
	}
}
