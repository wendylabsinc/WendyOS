package twin

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
)

func TestSavedAisleSearchIsOnlyConfiguration(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	config := &aisleSearch{Frame: "room/revision", Digest: "digest", Serial: "robot", Profile: displayregistration.Aisle{Heading: 0, WallSide: -.5, CupboardSide: -.2, CupboardStart: -.1, CounterSide: .4}, Reference: roomGo2Pose{-1.4, .02, .1}, Appearance: make([]byte, 32*18)}
	if err = s.saveAisleSearch(config.Frame, config.Serial, config); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded := s.loadAisleSearch(config.Frame, config.Digest, config.Serial)
	if loaded == nil || loaded.Reference != config.Reference || loaded.Profile != config.Profile {
		t.Fatal("valid search configuration lost on restart")
	}
	if s.loadAisleSearch(config.Frame, "another", config.Serial) != nil || s.loadAisleSearch(config.Frame, config.Digest, "new robot") != nil || s.loadAisleSearch("new room", config.Digest, config.Serial) != nil {
		t.Fatal("stale config crossed device/scan bounds")
	}
	info, err := os.Stat(s.aisleSearchPath(config.Frame, config.Serial))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("descriptor permissions")
	}
	if err = s.saveAisleSearch(config.Frame, config.Serial, nil); err != nil || s.loadAisleSearch(config.Frame, config.Digest, config.Serial) != nil {
		t.Fatal("manual replacement retained default search")
	}
}

func TestAisleSearchRequiresTwoDistinctConsistentFreshScans(t *testing.T) {
	at := time.Now()
	cfg := &aisleSearch{Frame: "room", Digest: "scan"}
	fit := roomGo2Pose{-.5, 0, .1}
	makeTrack := func() *go2DisplayTrack {
		return &go2DisplayTrack{ctx: context.Background(), latest: displaySample{at: at, received: at}, stationary: displaySample{at: at.Add(-2 * time.Second)}, stationaryID: uuid.New()}
	}
	sample := func(i byte, at time.Time) aisleSearchCandidate {
		return aisleSearchCandidate{frame: "room", digest: "scan", scan: [32]byte{i}, at: at, camera: at, fit: fit}
	}
	tr := makeTrack()
	first := sample(1, at)
	tr.confirmAisleSearch(cfg, first, at)
	if tr.anchor != nil || tr.searchCandidate == nil {
		t.Fatal("single scan made a position")
	}
	next := at.Add(time.Second)
	tr.latest.at = next
	tr.latest.received = next
	repeated := sample(1, next)
	tr.confirmAisleSearch(cfg, repeated, next)
	if tr.anchor != nil {
		t.Fatal("duplicate occupancy made a position")
	}
	second := sample(2, next)
	second.camera = at
	tr.confirmAisleSearch(cfg, second, next)
	if tr.anchor != nil {
		t.Fatal("old camera frame was reused")
	}
	second.camera = next
	tr.confirmAisleSearch(cfg, second, next)
	if tr.anchor == nil || !tr.anchor.checked.Equal(next) || tr.anchor.room != fit || tr.anchor.method != "assisted_lidar_odometry" {
		t.Fatal("two new good scans failed to reacquire")
	}
	tr = makeTrack()
	tr.confirmAisleSearch(cfg, first, at)
	tr.latest.at = next
	tr.latest.received = next
	tr.stationaryID = uuid.New()
	tr.confirmAisleSearch(cfg, second, next)
	if tr.anchor != nil {
		t.Fatal("stationarity epoch changed between scans")
	}
}

func TestGo2AisleAppearanceRefusesFlatAndForeignImages(t *testing.T) {
	grey := make([]byte, 1280*720)
	dark := sceneDescriptor(grey)
	if matchScene(dark, dark) {
		t.Fatal("covered lens matched")
	}
	for y := 0; y < 720; y++ {
		for x := 0; x < 1280; x++ {
			grey[y*1280+x] = byte(30 + (x%640)/4 + (y%360)/8)
		}
	}
	a := sceneDescriptor(grey)
	for i := range grey {
		grey[i] += 8
	}
	if !matchScene(a, sceneDescriptor(grey)) {
		t.Fatal("small illumination shift changed place")
	}
	for i := range grey {
		grey[i] = 255 - grey[i]
	}
	if matchScene(a, sceneDescriptor(grey)) {
		t.Fatal("foreign view accepted")
	}
}
