package data

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Payloads in a finalized episode are immutable. Upload and labeling replace
// the manifest atomically, and deletion moves the whole directory. Measure
// sealed episodes once for the upcoming rotation, then check those identities
// again at start. Never cache active recordings or use an estimate to evict.
const (
	maxPreparedEpisodes = 4096
	rollingScanLifetime = 12 * time.Second
	// Normal rotations replace a clip or two. For larger cleanups, use
	// the ordinary full scan once rather than repeatedly planning batches.
	maxRollingEvictions = 8
)

type rollingScan struct {
	until  time.Time
	sealed map[string]sealedMeasurement
}

type sealedMeasurement struct {
	dir, manifest os.FileInfo
	candidate     evictionCandidate
}

var errRefreshQuota = errors.New("quota pressure requires a fresh episode scan")

// quotaReview requests a second inventory before any removal. Every proposed
// victim must get a fresh payload walk and manifest read, even if its identity
// is unchanged. The rest of the sealed inventory gets another identity check.
type quotaReview struct {
	paths    map[string]bool
	revision uint64
}

func (*quotaReview) Error() string { return "verify episodes selected for quota eviction" }

func (review *quotaReview) scan(root string, prepared *rollingScan) (storeScan, error) {
	// Start has taken exclusive ownership of this single-use measurement.
	for path := range review.paths {
		delete(prepared.sealed, filepath.Base(path))
	}
	scan, err := scanEpisodeStoreWith(root, prepared)
	scan.reviewed = review
	return scan, err
}

// Check the whole proposed deletion set before touching the first episode.
// Recompute it under the lock after the review, so new pins, upload states,
// partial recordings and changes to free space all affect the final decision.
func (scan storeScan) checkEvictions(candidates []evictionCandidate, needed int64, revision uint64) error {
	if scan.reused == 0 || needed <= 0 {
		return nil
	}
	review := &quotaReview{paths: make(map[string]bool), revision: revision}
	for _, c := range candidates {
		if len(review.paths) == maxRollingEvictions || c.quarantined || (scan.reviewed != nil && !scan.reviewed.paths[c.path]) {
			return errRefreshQuota
		}
		review.paths[c.path] = true
		needed -= c.size
		if needed <= 0 {
			break
		}
	}
	if needed > 0 {
		// Exhaustion must also be based on a full current measurement.
		return errRefreshQuota
	}
	if scan.reviewed == nil {
		return review
	}
	return nil
}

// PrepareRollingStore moves the long walk off the stop/start boundary. There
// is at most one preparer and one pending scan per manager. This is read-only
// and optional: ordinary start still handles all misses and scan errors.
func (m *Manager) PrepareRollingStore(ctx context.Context) {
	if !m.preparingStore.TryLock() {
		return
	}
	defer m.preparingStore.Unlock()
	start := time.Now()
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	scan := &rollingScan{until: start.Add(rollingScanLifetime), sealed: make(map[string]sealedMeasurement)}
	for _, entry := range entries {
		if ctx.Err() != nil || len(scan.sealed) >= maxPreparedEpisodes {
			break
		}
		id := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".partial") || strings.HasSuffix(id, unrecoverableSuffix) {
			continue
		}
		dir := filepath.Join(m.root, id)
		info, err := entry.Info()
		if err != nil {
			continue
		}
		file, err := os.Lstat(filepath.Join(dir, "manifest.json"))
		if err != nil || !file.Mode().IsRegular() {
			continue
		}
		mf, err := readManifest(dir)
		if err != nil || mf.ID != id || (mf.State != "complete" && mf.State != "interrupted") {
			continue
		}
		size, err := measureSealedPayload(ctx, dir)
		if err != nil {
			continue
		}
		scan.sealed[id] = sealedMeasurement{dir: info, manifest: file, candidate: sealedCandidate(dir, size, mf)}
	}
	if len(scan.sealed) == 0 || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	m.mu.Lock()
	m.preparedStore = scan
	m.mu.Unlock()
}

// Unlike the best-effort live measurement, a prepared measurement must be
// complete. Stop between files on cancellation, even for large image sets.
func measureSealedPayload(ctx context.Context, dir string) (int64, error) {
	var size int64
	err := filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return ErrEpisodeEntryNotRegular
		}
		size += info.Size()
		return nil
	})
	return size, err
}

func (m *Manager) takeRollingScan() *rollingScan {
	m.mu.Lock()
	defer m.mu.Unlock()
	prepared := m.preparedStore
	m.preparedStore = nil
	if prepared == nil || !time.Now().Before(prepared.until) {
		return nil
	}
	return prepared
}

func unchangedFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime())
}

func (p *rollingScan) lookup(entry os.DirEntry) (evictionCandidate, bool) {
	if p == nil {
		return evictionCandidate{}, false
	}
	cached, ok := p.sealed[entry.Name()]
	if !ok {
		return evictionCandidate{}, false
	}
	dir, err := entry.Info()
	if err != nil || !unchangedFile(cached.dir, dir) {
		return evictionCandidate{}, false
	}
	file, err := os.Lstat(filepath.Join(cached.candidate.path, "manifest.json"))
	return cached.candidate, err == nil && unchangedFile(cached.manifest, file)
}

func sealedCandidate(dir string, size int64, mf Manifest) evictionCandidate {
	return evictionCandidate{path: dir, started: mf.StartedUnixNanos, size: size, id: mf.ID,
		campaign: mf.Trigger.CampaignName, tier: evictionTier(mf.Upload.State)}
}
