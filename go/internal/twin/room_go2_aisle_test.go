package twin

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
)

func TestDisplayAisleMustMatchSavedMetricRoom(t *testing.T) {
	a := displayregistration.Aisle{Heading: math.Pi / 2, WallSide: -.5, CupboardSide: -.2, CupboardStart: -.1, CounterSide: .4, CounterEnd: 0}
	// Along +Y in the Z-up scan is native -Z. Right is +X.
	face := func(v, lo, hi float64) []float64 { return []float64{v, -.2, -lo, v, -.2, -hi, v, .7, -hi} }
	geometry := &RoomLocalizationGeometry{Architecture: face(-.5, -3, 2), Furniture: append(face(-.2, -.1, 1), face(.4, -2, 0)...)}
	if !matchesAisleGeometry(geometry, a) {
		t.Fatal("measured aisle rejected")
	}
	a.CounterEnd += .1
	if matchesAisleGeometry(geometry, a) {
		t.Fatal("different counter corner accepted")
	}
	a.CounterEnd -= .1
	a.Heading = 0
	if matchesAisleGeometry(geometry, a) {
		t.Fatal("foreign axis accepted")
	}
}

func TestDisplayAisleCorrectionAndWithdrawal(t *testing.T) {
	now := time.Now()
	profile := displayregistration.Aisle{Heading: 0, WallSide: -.5, CupboardSide: -.2, CupboardStart: 0, CounterSide: .4, CounterEnd: -.1}
	seed := displayAnchor{frame: "room", digest: "saved", method: "assisted_lidar_odometry", room: roomGo2Pose{-1.5, 0, .1}, aisle: &profile, checked: now}
	newTrack := func() *go2DisplayTrack {
		copy := seed
		return &go2DisplayTrack{ctx: context.Background(), anchor: &copy, latest: displaySample{at: now, received: now}}
	}
	fit := roomGo2Pose{-1.55, 0, .07}
	tr := newTrack()
	n := now.Add(3 * time.Second)
	tr.correctDisplayAisle(tr.anchor, fit, roomGo2Pose{}, n)
	if tr.anchor == nil || tr.anchor.room != fit || !tr.anchor.checked.Equal(n) {
		t.Fatal("valid live correction was discarded")
	}
	tr.correctDisplayAisle(tr.anchor, seed.room, roomGo2Pose{}, now)
	if tr.anchor == nil || tr.anchor.room != fit {
		t.Fatal("old result replaced recent map")
	}
	for _, test := range []struct {
		name           string
		measured, odom roomGo2Pose
		age            time.Duration
	}{
		{"contradictory position", roomGo2Pose{-.6, 0, 0}, roomGo2Pose{}, time.Second},
		{"contradictory heading", roomGo2Pose{-1.5, 0, .7}, roomGo2Pose{}, time.Second},
		{"expired hint", fit, roomGo2Pose{}, aisleHintLifetime},
		{"outside aisle", fit, roomGo2Pose{0, 2, 0}, time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			tr := newTrack()
			tr.correctDisplayAisle(tr.anchor, test.measured, test.odom, now.Add(test.age))
			if tr.anchor != nil {
				t.Fatal("incorrect track was retained")
			}
		})
	}
	tr = newTrack()
	tr.latest.at = now.Add(aisleFixLifetime)
	tr.latest.received = tr.latest.at
	out := roomGo2Reading{Frame: "room", Digest: "saved", Expires: float64(tr.latest.at.Add(time.Second).UnixMilli()) / 1000}
	tr.fill(&out, tr.latest.at)
	if out.Pose != nil || tr.anchor == nil {
		t.Fatal("expired pose must be hidden; stationary search hint retained")
	}
	tr.correctDisplayAisle(tr.anchor, fit, roomGo2Pose{}, tr.latest.at)
	if tr.anchor == nil || !tr.anchor.checked.Equal(tr.latest.at) {
		t.Fatal("fresh scan could not reacquire stationary hint")
	}
	tr = newTrack()
	tr.anchor.leftStationary = true
	tr.correctDisplayAisle(tr.anchor, fit, roomGo2Pose{}, now.Add(aisleFixLifetime))
	if tr.anchor != nil {
		t.Fatal("expired moving track was reacquired")
	}

}

func TestDisplayStationaryAisleHeadingComesFromScan(t *testing.T) {
	now := time.Now()
	area := displayregistration.Aisle{Heading: 0, WallSide: -.5, CupboardSide: -.2, CupboardStart: 0, CounterSide: .4, CounterEnd: -.1}
	tr := go2DisplayTrack{ctx: context.Background(), latest: displaySample{at: now, received: now}}
	tr.anchor = &displayAnchor{frame: "room", digest: "geometry", method: "assisted_lidar_odometry", room: roomGo2Pose{-1.2, 0, 1.4}, aisle: &area, checked: now.Add(-4 * time.Second)}
	out := roomGo2Reading{Frame: "room", Digest: "geometry", Expires: float64(now.Add(time.Minute).UnixMilli()) / 1000}
	tr.latest.Heading = 2 * math.Pi / 180
	tr.fill(&out, now)
	if out.Pose == nil || out.Pose.Heading != 1.4 || out.Registered != float64(tr.anchor.checked.UnixMilli())/1000 || out.RegistrationExpires != out.Registered+20 {
		t.Fatal(out)
	}
	tr.latest.Heading = 4 * math.Pi / 180
	out = roomGo2Reading{Frame: "room", Digest: "geometry", Expires: float64(now.Add(time.Minute).UnixMilli()) / 1000}
	tr.fill(&out, now)
	if out.Pose != nil || out.Reason == "" {
		t.Fatal("unconfirmed stationary turn displayed")
	}
}
