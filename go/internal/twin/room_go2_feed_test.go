package twin

import (
	"context"
	"testing"
	"time"
)

func TestRoomGo2FeedSharesSampleAndExpiresPose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &roomGo2Feed{ctx: ctx, track: &go2DisplayTrack{ctx: ctx, serial: "dog"}, frame: "room/revision", digest: "model", ready: make(chan struct{})}
	f.latest = f.empty("")
	f.latest.Expires = float64(time.Now().Add(4*time.Second).UnixMilli()) / 1000
	f.latest.Pose = &roomGo2Pose{X: 1.5}
	close(f.ready)
	s := Server{roomFeeds: map[string]*roomGo2Feed{"room": f}}
	for i := 0; i < 3; i++ {
		shared := s.roomGo2Feed(f.track, f.frame, f.digest)
		if shared != f || shared.read(ctx).Pose == nil {
			t.Fatal("a second viewer did not receive the active physical sample")
		}
	}
	f.latest.Expires = float64(time.Now().Add(-time.Second).UnixMilli()) / 1000
	expired := f.read(ctx)
	if expired.Pose != nil || expired.Frame != f.frame || expired.Serial != f.track.serial || expired.Status != "unavailable" {
		t.Fatal(expired)
	}
	f.latest.Expires = float64(time.Now().Add(time.Second).UnixMilli()) / 1000
	cancel()
	if f.read(ctx).Pose != nil {
		t.Fatal("a closed sensor subscription published a pose")
	}
}

func TestRoomGo2HistoryOnlyRestoresHistoricalPinsForSameRoomAndRobot(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := float64(now.UnixMilli()) / 1000
	row := roomGo2Reading{Status: "located", Source: "physical", Frame: "room/revision", Digest: "model", Serial: "dog", Method: "assisted_lidar_odometry", Observed: at, Expires: at + 4, Pose: &roomGo2Pose{X: 1, Y: 2, Heading: .5}}
	if got := store.go2History(row, now); got == nil || got.Pose != *row.Pose {
		t.Fatal(got)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	row.Status, row.Pose, row.Expires = "unavailable", nil, 0
	if got := reopened.go2History(row, now.Add(time.Hour)); got == nil || got.Observed != at {
		t.Fatal(got)
	}
	for _, other := range []roomGo2Reading{{Frame: "another/revision", Digest: "model", Serial: "dog"}, {Frame: "room/revision", Digest: "another", Serial: "dog"}, {Frame: "room/revision", Digest: "model", Serial: "other"}} {
		if got := reopened.go2History(other, now); got != nil {
			t.Fatal("crossed robot or room identity", got)
		}
	}
}
