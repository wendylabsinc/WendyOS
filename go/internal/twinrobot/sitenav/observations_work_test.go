package sitenav

import (
	"reflect"
	"testing"
	"time"
)

func prepareTestCloud(t *testing.T, o *Observations, at time.Time, content byte, active, waiting *CloudWork) *CloudWork {
	t.Helper()
	w, err := o.PrepareCloud(supervisedMap(t, "1.792945e+09", content), true, at, at, active, waiting)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestCloudWorkChangingClockFencesEarlierExactMaps(t *testing.T) {
	o := Observations{TrackSupervisedArrival: true}
	o.SetArrivalTiming(true)
	start := time.Unix(1792944875, 0)
	supervisedPose(t, &o, start)
	first := start.Add(20 * time.Millisecond)
	if err := o.Receive(CloudTopic, supervisedMap(t, "1792944875.020000", 1), true, first, first); err != nil {
		t.Fatal(err)
	}
	second := start.Add(40 * time.Millisecond)
	w, err := o.PrepareCloud(supervisedMap(t, "1792944875.040000", 2), true, second, second, nil, nil)
	if err != nil || o.CloudAt.IsZero() {
		t.Fatalf("no initial precise map: %v", err)
	}
	w.Extract()
	third := start.Add(60 * time.Millisecond)
	prepareTestCloud(t, &o, third, 3, w, nil)
	if !o.CloudAt.IsZero() || o.PublishCloud(w, third) == nil || !o.CloudAt.IsZero() {
		t.Fatal("precise scan survived a timing transition")
	}
}

func TestCloudWorkRetainsOriginalTimesAndAdvancingOdometry(t *testing.T) {
	o := Observations{TrackSupervisedArrival: true, ClockOffset: 70 * time.Millisecond}
	o.SetArrivalTiming(true)
	start := time.Unix(1792945475, 0)
	var active *CloudWork
	for i := range 6 {
		now := start.Add(time.Duration(i) * 100 * time.Millisecond)
		supervisedPose(t, &o, now)
		active.AdvancePose(&o, now)
		stamp := now.Add(25 * time.Millisecond)
		next := prepareTestCloud(t, &o, stamp, byte(i), active, nil)
		if !o.CloudAt.Before(stamp) {
			t.Fatal("unprocessed scan was published")
		}
		after := now.Add(50 * time.Millisecond)
		supervisedPose(t, &o, after)
		active.AdvancePose(&o, after)
		next.AdvancePose(&o, after)
		if active != nil {
			active.Extract()
			end := now.Add(85 * time.Millisecond)
			if err := o.PublishCloud(active, end); err != nil {
				t.Fatal(err)
			}
			if !o.Pose.Received.Equal(after) || !o.Pose.Captured.Equal(after) || !o.CloudAt.Equal(stamp.Add(-100*time.Millisecond)) || !o.CloudAt.Equal(o.CloudReceived) {
				t.Fatal("work rewrote a pose or scan timestamp")
			}
			if err := o.SupervisedArrivalReady(end); (err == nil) != (i >= 3) {
				t.Fatalf("after %d complete brackets: %v", i, err)
			}
		}
		active = next
	}
	deadline := o.CloudAt.Add(SupervisedArrivalMaxAge + time.Millisecond)
	supervisedPose(t, &o, deadline.Add(-95*time.Millisecond))
	supervisedPose(t, &o, deadline)
	if o.SupervisedArrivalReady(deadline) == nil {
		t.Fatal("unprocessed scan extended completed grid deadline")
	}
}

func TestCloudWorkPreservesOrderedGeometry(t *testing.T) {
	a, b := Observations{TrackSupervisedArrival: true}, Observations{TrackSupervisedArrival: true}
	a.SetArrivalTiming(true)
	b.SetArrivalTiming(true)
	at := time.Unix(1792945475, 0)
	for i := range 4 {
		supervisedPose(t, &a, at)
		supervisedPose(t, &b, at)
		stamp := at.Add(25 * time.Millisecond)
		if err := a.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", byte(i)), true, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		work := prepareTestCloud(t, &b, stamp, byte(i), nil, nil)
		work.Extract()
		if err := b.PublishCloud(work, stamp); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("extracted state differs after %d", i+1)
		}
		at = at.Add(time.Millisecond * 100)
	}
}

func TestCloudWorkCannotRenewOnInvalidInput(t *testing.T) {
	for _, fault := range []string{"repeat", "missed pose", "timing changed", "late", "malformed", "invalid pose", "coalesced rollback", "skipped repeated map", "older work"} {
		t.Run(fault, func(t *testing.T) {
			o, now := supervisedFixture(t)
			stamp := now.Add(35 * time.Millisecond)
			w := prepareTestCloud(t, &o, stamp, 4, nil, nil)
			w.Extract()
			end := stamp.Add(20 * time.Millisecond)
			switch fault {
			case "coalesced rollback", "skipped repeated map":
				supervisedPose(t, &o, end)
				w.AdvancePose(&o, end)
				queued := prepareTestCloud(t, &o, end.Add(50*time.Millisecond), 5, w, nil)
				if fault == "coalesced rollback" {
					_, err := o.PrepareCloud(supervisedMap(t, "1.792945e+09", 6), true, end.Add(40*time.Millisecond), end.Add(55*time.Millisecond), w, queued)
					if err == nil {
						t.Fatal("accepted out of order map")
					}
				} else {
					prepareTestCloud(t, &o, end.Add(65*time.Millisecond), 5, w, queued)
				}
				if o.SupervisedArrivalReady(end) == nil {
					t.Fatal("invalid queued map left the existing grant usable")
				}
				return
			case "repeat":
				w = prepareTestCloud(t, &o, end, 1, nil, nil)
				w.Extract()
				if o.SupervisedArrivalReady(end) == nil {
					t.Fatal("frozen scan needs to fail before publication")
				}
			case "malformed":
				if _, err := o.PrepareCloud([]byte("bad"), true, end, end, w, nil); err == nil || o.SupervisedArrivalReady(end) == nil {
					t.Fatal("malformed map")
				}
				return
			case "late":
				end = stamp.Add(MaxAge + time.Millisecond)
			case "timing changed":
				o.SetArrivalTiming(false)
			case "missed pose":
				end = stamp.Add(arrivalBracket + time.Millisecond)
			case "invalid pose":
				if err := o.Receive(PoseTopic, []byte("bad"), false, end, end); err == nil {
					t.Fatal("bad pose")
				}
				w.AdvancePose(&o, end)
			case "older work":
				if err := o.Receive(CloudTopic, supervisedMap(t, "1.792945e+09", 7), true, end, end); err != nil {
					t.Fatal(err)
				}
			}
			err := o.PublishCloud(w, end)
			if (fault == "late" || fault == "older work" || fault == "timing changed") && err == nil {
				t.Fatal("published expired work")
			}
			if o.SupervisedArrivalReady(end) == nil {
				t.Fatal("invalid map evidence was accepted")
			}
		})
	}
}
