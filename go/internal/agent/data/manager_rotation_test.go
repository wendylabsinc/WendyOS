package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRollingStoreRechecksChangedEpisodesAndMutableBytes(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opts := StartOptions{Sources: []string{"applications"}}
	keep := recordEpisode(t, m, opts)
	changed := recordEpisode(t, m, opts)
	removed := recordEpisode(t, m, opts)
	setUploadState(t, m, changed.ID, "pending", "rolling")
	m.PrepareRollingStore(t.Context())
	setUploadState(t, m, changed.ID, "uploaded", "rolling")
	if _, err := m.DeleteEpisode(removed.ID); err != nil {
		t.Fatal(err)
	}
	recordEpisode(t, m, opts)
	for _, name := range []string{"new.partial", ".recordings", trashDirName, "damaged" + unrecoverableSuffix, "missing-manifest"} {
		dir := filepath.Join(m.root, name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pending.bin"), []byte("current bytes"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	prepared := m.takeRollingScan()
	if prepared == nil || prepared.sealed[keep.ID].candidate.size == 0 || m.takeRollingScan() != nil {
		t.Fatal("expected a single prepared measurement")
	}
	got, err := scanEpisodeStoreWith(m.root, prepared)
	if err != nil || got.reused != 1 {
		t.Fatalf("expected only the unchanged episode to be reused, got %d: %v", got.reused, err)
	}
	want, err := scanEpisodeStore(m.root)
	got.reused = 0
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh and prepared quota decisions differ: %+v vs %+v, %v", got, want, err)
	}
}

func TestRollingStoreExpiresAndRejectsCancelledWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, err := NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		recordEpisode(t, m, StartOptions{Sources: []string{"applications"}})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		m.PrepareRollingStore(ctx)
		if m.takeRollingScan() != nil {
			t.Fatal("cancelled scan is reusable")
		}
		m.PrepareRollingStore(t.Context())
		time.Sleep(rollingScanLifetime)
		if m.takeRollingScan() != nil {
			t.Fatal("expired scan is reusable")
		}
	})
}

func TestRollingStoreDoesNotEvictFromPreparedMeasurements(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opts := StartOptions{ContinuousCampaign: true, Sources: []string{"applications"}}
	first := recordEpisode(t, m, opts)
	m.PrepareRollingStore(t.Context())
	m.SetQuota(episodeSize(t, m, first.ID)+1, 0)
	// Force apparent pressure. A fresh measurement must precede deletion.
	size := m.preparedStore.sealed[first.ID]
	size.candidate.size += 1024
	m.preparedStore.sealed[first.ID] = size
	second := recordEpisode(t, m, opts)
	if _, err := m.episodeDir(first.ID); err != nil {
		t.Fatal("a prepared measurement caused eviction despite available space", err)
	}
	m.BeginDownload(first.ID)
	defer m.EndDownload(first.ID)
	m.PrepareRollingStore(t.Context())
	recordEpisode(t, m, opts)
	if _, err := m.episodeDir(first.ID); err != nil {
		t.Fatal("a pinned episode was evicted", err)
	}
	if _, err := m.episodeDir(second.ID); !os.IsNotExist(err) {
		t.Fatal("the unpinned episode did not make room under genuine pressure", err)
	}
}

func TestRollingStoreRemeasuresEveryProposedEviction(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opts := StartOptions{ContinuousCampaign: true, Sources: []string{"applications"}}
	first := recordEpisode(t, m, opts)
	second := recordEpisode(t, m, opts)
	third := recordEpisode(t, m, opts)
	// In-place truncation changes neither the episode directory nor its
	// manifest. Shrinking just the second proposed victim can make even
	// the first eviction unnecessary.
	payload := filepath.Join(m.root, second.ID, "payload.bin")
	size := episodeSize(t, m, first.ID) + 1024
	if err := os.WriteFile(payload, make([]byte, size), 0o640); err != nil {
		t.Fatal(err)
	}
	m.PrepareRollingStore(t.Context())
	scan, err := scanEpisodeStore(m.root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetQuota(scan.used-size, 0)
	discoveries := 0
	m.SetSourceProvider(func(context.Context) []Source {
		discoveries++
		if err := os.Truncate(payload, 0); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	recordEpisode(t, m, opts)
	if discoveries != 1 {
		t.Fatalf("ordinary review unexpectedly repeated source discovery %d times", discoveries)
	}
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if _, err := m.episodeDir(id); err != nil {
			t.Fatalf("removed %s despite sufficient space: %v", id, err)
		}
	}
}

func TestRollingStoreReviewRejectsConcurrentChangesBeforeRemoval(t *testing.T) {
	for _, change := range []string{"pin", "upload-tier", "start", "remove", "larger-deficit"} {
		t.Run(change, func(t *testing.T) {
			m, err := NewManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			opts := StartOptions{Sources: []string{"applications"}}
			first := recordEpisode(t, m, opts)
			second := recordEpisode(t, m, opts)
			third := recordEpisode(t, m, opts)
			m.PrepareRollingStore(t.Context())
			prepared := m.takeRollingScan()
			scan, err := scanEpisodeStoreWith(m.root, prepared)
			if err != nil || scan.reused != 3 {
				t.Fatalf("initial inventory: reused %d, error %v", scan.reused, err)
			}
			m.SetQuota(episodeSize(t, m, third.ID), 0)
			m.mu.Lock()
			err = m.enforceQuotaLocked(scan)
			m.mu.Unlock()
			review, ok := err.(*quotaReview)
			if !ok || len(review.paths) != 2 || !review.paths[filepath.Join(m.root, first.ID)] || !review.paths[filepath.Join(m.root, second.ID)] {
				t.Fatalf("expected review of first and second episodes, got %#v", err)
			}
			scan, err = review.scan(m.root, prepared)
			if err != nil || scan.reused != 1 {
				t.Fatalf("review: reused %d, error %v", scan.reused, err)
			}
			// Interleave at the last possible moment, after the review's read
			// of each file but before Start retakes the manager lock.
			switch change {
			case "pin":
				m.BeginDownload(second.ID)
				defer m.EndDownload(second.ID)
			case "upload-tier":
				if _, err := m.UpdateUploadState(second.ID, func(ws *WorkflowState) { ws.State = "pending" }); err != nil {
					t.Fatal(err)
				}
			case "start":
				m.SetQuota(DefaultMaxQuotaBytes, 0)
				if _, err := m.Start(opts); err != nil {
					t.Fatal(err)
				}
				defer m.Stop(AdHocEpisodeKey)
				m.SetQuota(episodeSize(t, m, third.ID), 0)
			case "remove":
				if _, err := m.DeleteEpisode(third.ID); err != nil {
					t.Fatal(err)
				}
			case "larger-deficit":
				m.SetQuota(1, 0)
			}
			m.mu.Lock()
			err = m.enforceQuotaLocked(scan)
			m.mu.Unlock()
			if !errors.Is(err, errRefreshQuota) {
				t.Fatalf("expected a fresh scan before any removal, got %v", err)
			}
			for _, id := range []string{first.ID, second.ID} {
				if _, err := m.episodeDir(id); err != nil {
					t.Fatalf("partially applied an invalidated plan to %s: %v", id, err)
				}
			}
		})
	}
}

func TestRollingStoreReselectsByCurrentUploadTierAndPins(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opts := StartOptions{ContinuousCampaign: true, Sources: []string{"applications"}}
	pinned := recordEpisode(t, m, opts)
	changed := recordEpisode(t, m, opts)
	uploaded := recordEpisode(t, m, opts)
	m.PrepareRollingStore(t.Context())
	scan, err := scanEpisodeStore(m.root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetQuota(scan.used-1, 0)
	m.SetSourceProvider(func(context.Context) []Source {
		m.SetSourceProvider(nil)
		m.BeginDownload(pinned.ID)
		if _, err := m.UpdateUploadState(changed.ID, func(ws *WorkflowState) { ws.State = "pending" }); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	defer m.EndDownload(pinned.ID)
	recordEpisode(t, m, opts)
	for _, id := range []string{pinned.ID, changed.ID} {
		if _, err := m.episodeDir(id); err != nil {
			t.Fatalf("removed a pinned or pending episode %s: %v", id, err)
		}
	}
	if _, err := m.episodeDir(uploaded.ID); !os.IsNotExist(err) {
		t.Fatalf("expected only the unpinned local episode to be removed: %v", err)
	}
}

func TestRollingStoreSlowStartDurationsAreAnonymous(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var messages []string
	m.SetWarnLogger(func(message string) { messages = append(messages, message) })
	opts := StartOptions{ContinuousCampaign: true, Sources: []string{"applications"}, Trigger: EpisodeTrigger{CampaignName: "private-name"}}
	recordEpisode(t, m, opts)
	m.PrepareRollingStore(t.Context())
	opts.SourceResolution = 780 * time.Millisecond
	final := recordEpisode(t, m, opts)
	if len(messages) != 1 || !strings.Contains(messages[0], "source resolution 780ms") || !strings.Contains(messages[0], "1 prepared") ||
		strings.Contains(messages[0], opts.Trigger.CampaignName) || strings.Contains(messages[0], final.ID) || strings.Contains(messages[0], m.root) {
		t.Fatalf("expected a duration-only slow-start diagnostic, got %v", messages)
	}
}

// Model a few days of short rolling episodes. Keep the 90,240 payload files
// empty: quota walks their metadata and never reads the payload bytes.
func BenchmarkRollingStoreScan(b *testing.B) {
	const episodes = 1410
	const bytesPerEpisode = 29*1024 + 512
	root := b.TempDir()
	var dirs []string
	var files []File
	for i := 0; i < 64; i++ {
		files = append(files, File{Path: fmt.Sprintf("camera-%d/segment-%02d", i/16, i),
			SHA256: strings.Repeat("a", 64), SourceID: "v4l2:/dev/video96"})
	}
	makeEpisode := func(i int) string {
		id := fmt.Sprintf("20261220T000000Z-%016x", i)
		dir := filepath.Join(root, id)
		for j := 0; j < 4; j++ {
			if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("camera-%d", j)), 0o750); err != nil {
				b.Fatal(err)
			}
		}
		for _, file := range files {
			if err := os.WriteFile(filepath.Join(dir, file.Path), nil, 0o640); err != nil {
				b.Fatal(err)
			}
		}
		mf := Manifest{ID: id, State: "complete", StartedUnixNanos: int64(i), Files: files,
			Upload: WorkflowState{State: "uploaded"}, Trigger: EpisodeTrigger{CampaignName: "rolling"}}
		manifest, err := json.MarshalIndent(mf, "", "  ")
		if err != nil {
			b.Fatal(err)
		}
		manifest = append(manifest, strings.Repeat(" ", max(0, bytesPerEpisode-len(manifest)))...)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o640); err != nil {
			b.Fatal(err)
		}
		return dir
	}
	for i := 0; i < episodes; i++ {
		dirs = append(dirs, makeEpisode(i))
	}
	b.Run("full", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			scan, err := scanEpisodeStore(root)
			if err != nil || len(scan.candidates) != episodes {
				b.Fatalf("scan: %d candidates, %v", len(scan.candidates), err)
			}
		}
	})
	b.Run("bytes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, dir := range dirs {
				dirBytes(dir)
			}
		}
	})
	b.Run("manifests", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, dir := range dirs {
				if _, err := readManifest(dir); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	m := &Manager{root: root}
	b.Run("prepare", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m.PrepareRollingStore(b.Context())
		}
	})
	b.Run("boundary", func(b *testing.B) {
		m.PrepareRollingStore(b.Context())
		prepared := m.takeRollingScan()
		b.ReportAllocs()
		for b.Loop() {
			scan, err := scanEpisodeStoreWith(root, prepared)
			if err != nil || scan.reused != episodes || scan.used != episodes*bytesPerEpisode {
				b.Fatalf("scan: reused %d, bytes %d, error %v", scan.reused, scan.used, err)
			}
		}
	})
	b.Run("evict-two", func(b *testing.B) {
		m.PrepareRollingStore(b.Context())
		prepared := m.takeRollingScan()
		if prepared == nil || len(prepared.sealed) != episodes {
			b.Fatal("missing prepared inventory")
		}
		m.SetQuota((episodes-2)*bytesPerEpisode, 0)
		b.ReportAllocs()
		for b.Loop() {
			scan, err := scanEpisodeStoreWith(root, prepared)
			if err != nil || scan.reused != episodes {
				b.Fatalf("initial scan: reused %d, error %v", scan.reused, err)
			}
			m.mu.Lock()
			err = m.enforceQuotaLocked(scan)
			m.mu.Unlock()
			review, ok := err.(*quotaReview)
			if !ok || len(review.paths) != 2 {
				b.Fatalf("expected a review of two episodes, got %v", err)
			}
			scan, err = review.scan(root, prepared)
			if err != nil || scan.reused != episodes-2 {
				b.Fatalf("review: reused %d, error %v", scan.reused, err)
			}
			m.mu.Lock()
			err = m.enforceQuotaLocked(scan)
			m.mu.Unlock()
			if err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			// Restore only the two actual deletions between measurements.
			for i := 0; i < 2; i++ {
				if _, err := os.Stat(dirs[i]); !os.IsNotExist(err) {
					b.Fatalf("episode %d should be gone, stat error %v", i, err)
				}
				dir := makeEpisode(i)
				info, err := os.Stat(dir)
				if err != nil {
					b.Fatal(err)
				}
				file, err := os.Stat(filepath.Join(dir, "manifest.json"))
				if err != nil {
					b.Fatal(err)
				}
				mf, err := readManifest(dir)
				if err != nil {
					b.Fatal(err)
				}
				prepared.sealed[mf.ID] = sealedMeasurement{dir: info, manifest: file, candidate: sealedCandidate(dir, bytesPerEpisode, mf)}
			}
			b.StartTimer()
		}
	})
}
