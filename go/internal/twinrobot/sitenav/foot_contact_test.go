package sitenav

import (
	"math"
	"testing"
	"time"
)

// The hardware lowstate uses this FR/FL/RR/RL order and omits both tick and
// foot position. Values are rounded from a stationary Go2 encoder sample.
var standingGo2Joints = []float64{
	-.032132, .837430, -1.418987, -.070176, .719741, -1.571760,
	.060754, .732210, -1.456616, .010579, .687642, -1.478621,
}

func standingGo2Pose(at time.Time) Pose {
	return Pose{Position: Point{-.005215, .030994}, Height: .311747,
		Roll: -.045309, Pitch: .010673, Yaw: 1.220922, Captured: at, Received: at}
}

func TestGo2FootContactsUseMeasuredJointsAndBaseOrientation(t *testing.T) {
	at := time.Unix(100, 0)
	var contacts footContacts
	loads := []int16{90, 86, 86, 94}
	for i := 0; i < 4; i++ {
		pose := standingGo2Pose(at)
		contacts.update(standingGo2Joints, loads, nil, at, pose)
		points := contacts.soles(pose, .025, at)
		if i < 2 && len(points) != 0 {
			t.Fatal("an impact or one frame established a planted foot")
		}
		if i >= 2 {
			want := []Vertex{{.202, .112, -.023}, {-.034, .263, -.026}, {.055, -.203, -.027}, {-.191, -.095, -.029}}
			if len(points) != len(want) {
				t.Fatalf("contact count %d", len(points))
			}
			for leg, p := range points {
				if math.Hypot(p.X-want[leg].X, p.Y-want[leg].Y) > .001 || math.Abs(p.Z-want[leg].Z) > .001 {
					t.Fatalf("leg %d at %+v, expected %+v", leg, p, want[leg])
				}
			}
		}
		at = at.Add(50 * time.Millisecond)
	}
}

func TestGo2FootContactsRequireFreshAndContinuousSupport(t *testing.T) {
	base := time.Unix(100, 0)
	for _, fault := range []string{"one impact", "unloaded", "saturated", "moving joint", "illegal joint", "nonfinite joint", "missing joint", "missing force", "stale", "future", "unsynchronized", "replayed pose", "replayed tick", "rolled back tick", "duplicate receipt", "long gap", "changed pose", "raised floor"} {
		t.Run(fault, func(t *testing.T) {
			var contacts footContacts
			force := []int16{90, 0, 0, 0}
			q := append([]float64(nil), standingGo2Joints...)
			var pose Pose
			var at time.Time
			floor := .025
			for i := 0; i < 4; i++ {
				at = base.Add(time.Duration(i) * 50 * time.Millisecond)
				pose = standingGo2Pose(at)
				tick := uint32(i + 1)
				if i == 3 {
					switch fault {
					case "unloaded":
						force[0] = 5
					case "saturated":
						force[0] = math.MaxInt16
					case "moving joint":
						q[0] += .1
					case "illegal joint":
						q[2] = 0
					case "nonfinite joint":
						q[1] = math.NaN()
					case "missing joint":
						q = q[:3]
					case "missing force":
						force = nil
					case "unsynchronized":
						pose.Captured = at.Add(-150 * time.Millisecond)
					case "replayed tick":
						tick--
					case "rolled back tick":
						tick = 1
					case "duplicate receipt":
						at = at.Add(-50 * time.Millisecond)
					case "long gap":
						at = at.Add(time.Second)
						pose = standingGo2Pose(at)
					}
				}
				if fault == "replayed pose" {
					pose.Captured = base
				}
				if fault != "one impact" || i == 3 {
					contacts.update(q, force, &tick, at, pose)
				}
			}
			switch fault {
			case "stale":
				at = at.Add(time.Second)
			case "future":
				at = at.Add(-time.Second)
			case "changed pose":
				pose.Yaw += .1
			case "raised floor":
				floor += .1
			}
			if points := contacts.soles(pose, floor, at); len(points) != 0 {
				t.Fatalf("accepted contact %+v", points)
			}
		})
	}
}

func TestGo2FootContactsResumeAfterTickWrapOrRestart(t *testing.T) {
	for _, lastTick := range []uint32{math.MaxUint32, 1000} {
		var contacts footContacts
		at := time.Unix(100, 0)
		for i, tick := range []uint32{lastTick - 2, lastTick - 1, lastTick, 0, 1, 2} {
			pose := standingGo2Pose(at)
			contacts.update(standingGo2Joints, []int16{90, 0, 0, 0}, &tick, at, pose)
			want := i == 2 || i == 5
			if confirmed := len(contacts.soles(pose, .025, at)) > 0; confirmed != want {
				t.Fatalf("last tick %d, packet %d: contact %v, want %v", lastTick, i, confirmed, want)
			}
			at = at.Add(50 * time.Millisecond)
		}
	}
}

func TestDepartureRechecksIsolatedContactAgainstEachScan(t *testing.T) {
	grid := floorGrid()
	foot := Vertex{.24, -.23, -.025}
	contact := cell(Point{foot.X, foot.Y})
	delete(grid.Floor, contact)
	grid.floorHeight = -.025
	departure := &Departure{feet: [4]Vertex{foot}, footCount: 1}
	if !grid.WithDeparture(departure).Floor[contact] || grid.Floor[contact] {
		t.Fatal("isolated contact should only be present in the departure grid")
	}

	// This neighbor is on the far side of the foot, outside the forward
	// sweep. Losing it must revoke the allowance for the contact itself.
	outside := Cell{contact.X, contact.Y - 1}
	delete(grid.Floor, outside)
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("contact next to an unobserved edge admitted")
	}
	grid.Floor[outside] = true
	grid.Obstacles[outside] = true
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("contact next to a drop admitted")
	}
	delete(grid.Obstacles, outside)
	grid.floorHeight += .15
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("old contact admitted after floor height changed")
	}
}
