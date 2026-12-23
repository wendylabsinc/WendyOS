package twinrobot

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestRememberedViewpointUsesRoomTransformAndMeasuredClearance(t *testing.T) {
	for _, mode := range []string{"clear", "unmeasured", "wrong frame", "too close", "superseded"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := readySiteRobot()
			r.alignment = sitenav.Alignment{Site: sitenav.Point{X: 5, Y: -4}, Rotation: math.Pi / 2}
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			frame := r.frame
			hint := sitenav.Point{X: 2, Y: 1}
			switch mode {
			case "unmeasured":
				r.allowUnobservedFloor = true
				r.observed.Grid.Floor = nil
			case "wrong frame":
				frame += "other"
			case "too close":
				hint = sitenav.Point{X: .4}
			case "superseded":
				r.Stop(1)
			}
			site := r.alignment.ToSite(hint)
			err = owner.DiscoveryStepToward(1, frame, site.X, -site.Y)
			if mode == "clear" {
				if err != nil || r.discoveryMove == nil || math.Abs(r.discoveryMove.yaw-math.Pi/6) > .01 || r.discoveryMove.target.Distance(hint) < .9 {
					t.Fatalf("unexpected viewpoint: %+v %v", r.discoveryMove, err)
				}
			} else if err == nil || r.moving || (mode != "superseded" && !errors.Is(err, ErrDiscoveryBlocked)) {
				t.Fatalf("unsafe recall motion: %v moving %v", err, r.moving)
			}
		})
	}
}
