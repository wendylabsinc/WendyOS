package sitenav

import (
	"context"
	"math"
	"testing"
)

func TestChairTorsoOverlap(t *testing.T) {
	const yaw = math.Pi / 4
	box := ChairVolume{X: 2, Z: -3, Yaw: yaw, HalfLength: .30, HalfWidth: .20, Bottom: -.8, Top: -.2}
	room, err := (LayeredRoom{}).WithChairs([]ChairVolume{box})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		x, y, yaw, height float64 // Relative to the chair axes and site floor datum.
		want              bool
	}{
		{"center", 0, 0, 0, -.45, true},
		{"nose overlaps", .45, 0, 0, -.45, true},
		{"turned alongside", .45, 0, math.Pi / 2, -.45, false},
		{"diagonal chair edge", .15, .25, 0, -.45, false},
		{"torso above", 0, 0, 0, -.1, false},
		{"seat above torso", 0, 0, 0, -.9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := math.Sincos(yaw)
			p := Point{box.X + c*tc.x - s*tc.y, -box.Z + s*tc.x + c*tc.y}
			if got := room.overlapsChair(p, yaw+tc.yaw, tc.height); got != tc.want {
				t.Fatalf("overlap = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRegistrationWithChairBesideRobot(t *testing.T) {
	arch, furniture := semanticFixture(t)
	model, err := NewLayeredRoom(arch, furniture)
	if err != nil {
		t.Fatal(err)
	}
	const rotation = .7
	position := Point{2.1, 3.2}
	input := RegistrationInput{Cloud: fixtureSurfaceCloud(t, arch, position, rotation), Pose: Pose{Height: .35}}
	chair := ChairVolume{X: position.X - .4, Z: -position.Y, HalfLength: .2, HalfWidth: .22, Top: .67}
	for _, overlap := range []bool{false, true} {
		if overlap {
			chair.X = position.X
		}
		m, err := model.WithChairs([]ChairVolume{chair})
		if err != nil {
			t.Fatal(err)
		}
		for _, track := range []bool{false, true} {
			var fits []RegistrationFit
			if track {
				fits, err = TrackSurfaces(context.Background(), m, input, PoseCandidate{Position: position, Rotation: rotation})
			} else {
				fits, err = RegisterSurfaces(context.Background(), m, input)
			}
			if err != nil {
				t.Fatal(err)
			}
			recovered := false
			for _, f := range fits {
				if (f.Valid || f.Plausible) && m.overlapsChair(f.Pose.Position, f.Pose.Rotation, .35) {
					t.Fatalf("accepted pose inside chair: %+v", f.Pose)
				}
				if f.Valid && f.Pose.Position.Distance(position) < .06 {
					recovered = true
				}
			}
			if recovered == overlap {
				t.Fatalf("overlap=%t tracking=%t recovered=%t", overlap, track, recovered)
			}
		}
	}
}
