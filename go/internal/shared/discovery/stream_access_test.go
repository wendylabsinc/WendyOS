package discovery

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// A repeat scan settles on the cached row its probe confirmed, without waiting
// for the device's advertisement. That row must still say the device is Closed.
func TestCollectLANRepeatScanKeepsAccessShape(t *testing.T) {
	shrinkDuration(t, &collectSettle, 20*time.Millisecond)

	path := filepath.Join(t.TempDir(), "devices.json")
	closed := wendyService("dev-30", "box", "box.local", "10.0.0.30", 50051)
	closed.TXTRecords["access"] = "closed"
	// A trusted computer: the probe answers, over a connection that is not mTLS.
	prober := func(_ context.Context, dev models.LANDevice) (models.LANDevice, error) {
		dev.AgentVersion = "9.9.9"
		dev.IsMTLS = false
		return dev, nil
	}
	opts := StreamOptions{UseCache: true, Prober: prober}

	advertising := func(ctx context.Context, _ string, emit func(MDNSService)) error {
		emit(closed)
		<-ctx.Done()
		return nil
	}
	useStreamSeams(t, advertising, cacheLoaderFor(path))
	first, err := CollectLAN(context.Background(), opts, 5*time.Second)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if len(first) != 1 || first[0].Access != "closed" {
		t.Fatalf("first scan must report the advertised access shape: %+v", first)
	}

	// The repeat scan hears nothing: only the probe confirms the cached row.
	useStreamSeams(t, newFakeBackend().fn, cacheLoaderFor(path))
	repeat, err := CollectLAN(context.Background(), opts, 5*time.Second)
	if err != nil {
		t.Fatalf("repeat scan: %v", err)
	}
	if len(repeat) != 1 || repeat[0].ID != "dev-30" || repeat[0].Access != "closed" {
		t.Fatalf("repeat scan lost the access shape: %+v", repeat)
	}
}

// A device that stops advertising access=closed and changes nothing else (its
// owner opened it) must surface as an update and lose the cached value.
func TestStreamAccessShapeChangeUpdatesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")

	fb := newFakeBackend()
	useStreamSeams(t, fb.fn, cacheLoaderFor(path))

	events, stop := startStream(t, StreamOptions{UseCache: true}) // browse-only

	closed := wendyService("dev-31", "box", "box.local", "10.0.0.31", 50051)
	closed.TXTRecords["access"] = "closed"
	fb.emit(t, closed)

	first := collectEvents(t, events, 1, 5*time.Second)[0]
	if first.Kind != LANFound || first.Device.Access != "closed" {
		t.Fatalf("first sighting must carry the advertised access shape: %+v", first.Device)
	}

	fb.emit(t, wendyService("dev-31", "box", "box.local", "10.0.0.31", 50051))

	opened := collectEvents(t, events, 1, 5*time.Second)[0]
	if opened.Kind != LANUpdated || opened.Device.Access != "" {
		t.Fatalf("a dropped access shape must surface as an update: %+v", opened)
	}
	stop()

	reloaded, err := discoverycache.LoadFrom(path)
	if err != nil {
		t.Fatalf("reload cache: %v", err)
	}
	fresh := reloaded.Fresh(time.Now())
	if len(fresh) != 1 || fresh[0].Device().Access != "" {
		t.Fatalf("the stale access shape must not stay cached: %+v", fresh)
	}
}
