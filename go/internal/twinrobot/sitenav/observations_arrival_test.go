package sitenav

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/pierrec/lz4/v4"
)

// Keep a fixed floor around the robot. Change occupancy at the far corner,
// not a receipt, a header, an estimated pose or the extracted floor grid.
func supervisedMap(t *testing.T, stamp string, content byte) []byte {
	t.Helper()
	header := fmt.Sprintf(`{"topic":%q,"data":{"stamp":%s,"origin":[0,0,0],"frame_id":"odom","resolution":0.05,"src_size":2048}}`, CloudTopic, stamp)
	raw := make([]byte, 2048)
	for i := range raw {
		raw[i] = 255
	}
	raw[len(raw)-1] = content
	packet := make([]byte, 4+len(header)+lz4.CompressBlockBound(len(raw)))
	binary.LittleEndian.PutUint16(packet, uint16(len(header)))
	copy(packet[4:], header)
	n, err := lz4.CompressBlock(raw, packet[4+len(header):], nil)
	if err != nil || n == 0 {
		t.Fatal(err)
	}
	return packet[:4+len(header)+n]
}

func supervisedPose(t *testing.T, o *Observations, at time.Time) {
	t.Helper()
	if err := o.Receive(PoseTopic, poseEnvelope(at.Add(o.ClockOffset), []float64{2, 2, .3}, true), false, at, at); err != nil {
		t.Fatal(err)
	}
}

func supervisedFixture(t *testing.T) (Observations, time.Time) {
	t.Helper()
	o := Observations{TrackSupervisedArrival: true, ClockOffset: 70 * time.Millisecond}
	o.SetArrivalTiming(true)
	start := time.Unix(1792945475, 0)
	for i := 0; i < 3; i++ {
		at := start.Add(time.Duration(i) * 100 * time.Millisecond)
		supervisedPose(t, &o, at)
		at = at.Add(25 * time.Millisecond)
		if err := o.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", byte(i)), true, at, at); err != nil {
			t.Fatal(err)
		}
		if o.Ready(at) != nil || o.SupervisedArrivalReady(at) == nil {
			t.Fatal("normal readiness changed or unbracketed map admitted")
		}
		at = at.Add(25 * time.Millisecond)
		supervisedPose(t, &o, at)
		if (o.SupervisedArrivalReady(at) == nil) != (i == 2) {
			t.Fatal("required three pairs", i, o.SupervisedArrivalReady(at))
		}
	}
	return o, start.Add(250 * time.Millisecond)
}

func TestSupervisedArrivalBracketExpiresWithoutRenewal(t *testing.T) {
	o, now := supervisedFixture(t)
	confirmed := o.CloudReceived
	// A new valid cloud does not immediately invalidate the preceding
	// bracket or renew it before the next independently advancing pose.
	next := now.Add(75 * time.Millisecond)
	if err := o.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", 4), true, next, next); err != nil {
		t.Fatal(err)
	}
	if err := o.SupervisedArrivalReady(next); err != nil {
		t.Fatal(err)
	}
	if o.SupervisedArrivalReady(next.Add(arrivalBracket+time.Millisecond)) == nil {
		t.Fatal("missing post-scan pose remained current")
	}
	supervisedPose(t, &o, next.Add(25*time.Millisecond))
	if err := o.SupervisedArrivalReady(next.Add(25 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if confirmed.Equal(o.arrival.window.confirmed) {
		t.Fatal("new bracket was not established")
	}
	for i := 1; i <= 6; i++ {
		supervisedPose(t, &o, next.Add(time.Duration(i)*50*time.Millisecond))
	}
	late := next.Add(SupervisedArrivalMaxAge + time.Millisecond)
	if o.Ready(late) != nil || o.SupervisedArrivalReady(late) == nil {
		t.Fatal("fresh poses alone kept the scan evidence alive")
	}
	// A new bracket after a gap must start the evidence window over.
	if err := o.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", 5), true, late, late); err != nil {
		t.Fatal(err)
	}
	supervisedPose(t, &o, late.Add(25*time.Millisecond))
	if o.SupervisedArrivalReady(late.Add(25*time.Millisecond)) == nil {
		t.Fatal("gap reused an earlier bracket")
	}
}

func TestSupervisedArrivalDiscardsBurstAndRequiresNewBrackets(t *testing.T) {
	o, now := supervisedFixture(t)
	at := now.Add(75 * time.Millisecond)
	deliver := func(content byte) {
		t.Helper()
		if err := o.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", content), true, at, at); err != nil {
			t.Fatal(err)
		}
	}
	deliver(4)
	supervisedPose(t, &o, at.Add(500*time.Microsecond))
	at = at.Add(time.Millisecond)
	deliver(5) // A burst can contain unique packets and advancing odometry.
	supervisedPose(t, &o, at.Add(10*time.Millisecond))
	if o.SupervisedArrivalReady(at.Add(10*time.Millisecond)) == nil {
		t.Fatal("one-millisecond burst counted as independently progressing maps")
	}
	for i := 0; i < 3; i++ {
		at = at.Add(125 * time.Millisecond)
		supervisedPose(t, &o, at.Add(-35*time.Millisecond))
		deliver(byte(6 + i))
		after := at.Add(10 * time.Millisecond)
		supervisedPose(t, &o, after)
		if (o.SupervisedArrivalReady(after) == nil) != (i == 2) {
			t.Fatal("burst did not require a complete new observation window", i)
		}
	}
}

func TestSupervisedArrivalRejectsRepeatedMapsAndUnreliableTiming(t *testing.T) {
	previous, now := supervisedFixture(t)
	for _, problem := range []string{"same", "cycle", "queue", "post-queue", "missing-post", "pose-gap", "pose-delay", "pose-repeat", "no-capture", "regression", "wrong-epoch", "wrong-precision", "toggle", "clear", "untracked"} {
		t.Run(problem, func(t *testing.T) {
			o := previous.CloudSnapshot()
			at := now.Add(75 * time.Millisecond)
			content := byte(4)
			stamp := "1.792945e+09"
			receipt := at
			var wantReject bool
			switch problem {
			case "same":
				content = 2
			case "cycle":
				content = 0
			case "queue":
				at = at.Add(arrivalBracket + time.Millisecond)
			case "pose-gap":
				supervisedPose(t, &o, now.Add(arrivalBracket+time.Millisecond))
				at = now.Add(200 * time.Millisecond)
				receipt = at
			case "pose-delay":
				raw := poseEnvelope(now.Add(o.ClockOffset-100*time.Millisecond), []float64{2, 2, .3}, true)
				if err := o.Receive(PoseTopic, raw, false, at, at); err == nil {
					t.Fatal("regressing sport pose admitted")
				}
			case "pose-repeat":
				raw := poseEnvelope(now.Add(o.ClockOffset), []float64{2, 2, .3}, true)
				if err := o.Receive(PoseTopic, raw, false, at, at); err == nil {
					t.Fatal("duplicate sport pose admitted")
				}
			case "no-capture":
				if err := o.Receive(PoseTopic, poseEnvelope(at, []float64{2, 2, .3}, false), false, at, at); err != nil {
					t.Fatal(err)
				}
				wantReject = true
			case "regression":
				receipt = o.CloudReceived
				wantReject = true
			case "wrong-epoch":
				stamp = "1.792940e+09"
				wantReject = true
			case "wrong-precision":
				stamp = "1792945475"
			case "toggle":
				o.SetArrivalTiming(false)
				o.SetArrivalTiming(true)
			case "clear":
				o.ClearCloud("stream restarted")
			case "untracked":
				o.TrackSupervisedArrival = false
			}
			packet := supervisedMap(t, stamp, content)
			packet[2] = 1 // Different wire envelope must not hide a repeated decoded map.
			err := o.Receive(CloudTopic, packet, true, receipt, at)
			if wantReject != (err != nil) {
				t.Fatalf("unexpected wire result: %v", err)
			}
			if problem == "post-queue" {
				ts := at.Add(10 * time.Millisecond)
				at = ts.Add(arrivalBracket + time.Millisecond)
				if err := o.Receive(PoseTopic, poseEnvelope(ts.Add(o.ClockOffset), []float64{2, 2, .3}, true), false, ts, at); err != nil {
					t.Fatal(err)
				}
			}
			if problem == "missing-post" {
				at = at.Add(50 * time.Millisecond)
				if err := o.Receive(CloudTopic, supervisedMap(t, stamp, 5), true, at, at); err != nil {
					t.Fatal(err)
				}
			}
			if o.SupervisedArrivalReady(at) == nil {
				t.Fatal("unreliable scan admitted")
			}
			if !wantReject && o.Ready(at) != nil {
				t.Fatal("baseline readiness changed", o.Ready(at))
			}
			supervisedPose(t, &o, at.Add(25*time.Millisecond))
			if o.SupervisedArrivalReady(at.Add(25*time.Millisecond)) == nil {
				t.Fatal("one more pose restored invalid scan proof")
			}
		})
	}
}
