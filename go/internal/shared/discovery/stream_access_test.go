package discovery

import (
	"context"
	"os"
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

func TestStreamUnchangedSightingReconcilesCachedAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	load := func() *discoverycache.Cache {
		t.Helper()
		cache, err := discoverycache.LoadFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	newStream := func(out chan<- LANEvent) *lanStream {
		return &lanStream{
			ctx:       context.Background(),
			out:       out,
			states:    make(map[string]*lanDeviceState),
			cache:     load(),
			annotator: func() func(*models.LANDevice) { return func(*models.LANDevice) {} },
		}
	}
	fileInfo := func() os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	events := make(chan LANEvent, 4)
	first := newStream(events)
	closed := wendyService("dev-32", "box", "box.local", "10.0.0.32", 50051)
	closed.TXTRecords["access"] = "closed"
	first.handleSighting(closed)
	first.flush()

	info := fileInfo()
	first.handleSighting(closed)
	first.flush()
	if !os.SameFile(info, fileInfo()) {
		t.Fatal("a sighting rewrote the cache while access already agreed")
	}

	// Only the second stream hears and saves the Open advertisement.
	second := newStream(make(chan LANEvent, 1))
	opened := wendyService("dev-32", "box", "box.local", "10.0.0.32", 50051)
	opened.TXTRecords["access"] = "open"
	opened.TXTRecords["assetid"] = "7"
	second.handleSighting(opened)
	second.finish()
	before := load().Fresh(time.Now())
	if len(before) != 1 || before[0].Access != "open" || before[0].AssetID != 7 {
		t.Fatalf("expected the second stream to save Open with asset ID 7, got %+v", before)
	}

	first.handleSighting(closed)
	first.finish()
	if len(events) != 1 {
		t.Fatalf("expected only the original sighting event, got %d events", len(events))
	}
	after := load().Fresh(time.Now())
	if len(after) != 1 || after[0].Access != "closed" || after[0].AssetID != before[0].AssetID ||
		!after[0].LastSeen.Equal(before[0].LastSeen) {
		t.Fatalf("expected only the saved access to change to Closed, before %+v, after %+v", before, after)
	}
}
