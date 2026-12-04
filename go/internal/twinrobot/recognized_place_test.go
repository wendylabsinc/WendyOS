package twinrobot

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestPlaceUsesValidatedCameraPosition(t *testing.T) {
	r, _ := readySiteRobot()
	r.alignment.Site = sitenav.Point{X: 4, Y: -3}
	now := time.Now()
	view, err := r.BeginObjectView(now.UnixNano(), 1280, 720)
	if err != nil {
		t.Fatal(err)
	}
	r.observed.Pose.Position.X += .01
	p, ok := r.PlaceInObjectView(view)
	if !ok || p.X != 4 || p.Z != 3 || p.Frame != r.frame || !p.Captured.Equal(now) {
		t.Fatal(p, ok)
	}
	r.commandSequence++
	if _, ok := r.PlaceInObjectView(view); ok {
		t.Fatal("superseded camera position accepted")
	}
	owner, err := r.BeginLocalizationSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	sv, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := owner.PlaceInSearchView(sv); !ok {
		t.Fatal("aligned camera pose unavailable")
	}
	r.frame = "other/revision"
	if _, ok := owner.PlaceInSearchView(sv); ok {
		t.Fatal("labeled a different map")
	}
}
