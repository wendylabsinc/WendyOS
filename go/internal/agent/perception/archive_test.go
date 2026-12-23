package perception

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func mediaRef(payload []byte) Evidence {
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	return Evidence{SourceID: "app:dev.wendy.perception/frames", Origin: "measured", RecordID: digest, SHA256: digest, Retained: true}
}

func TestTimelineSelectsEvidenceBeyondTemporaryCache(t *testing.T) {
	s := openTest(t, DefaultLimits())
	selected := []byte("selected frame bytes")
	unused := []byte("unused frame bytes")
	for _, payload := range [][]byte{selected, unused} {
		if err := s.CacheMedia("frames", payload, start); err != nil {
			t.Fatal(err)
		}
	}
	o := observation("camera", "objects", 0, Text("cat"))
	o.Evidence = []Evidence{mediaRef(selected)}
	ingest(t, s, o)
	now := start.Add(11 * time.Minute)
	if err := s.Tick(now); err != nil {
		t.Fatal(err)
	}
	meta, data, err := s.ReadMedia("frames", mediaRef(selected).SHA256, now)
	if err != nil || !meta.Pinned || !bytes.Equal(data, selected) {
		t.Fatalf("selected evidence expired early: %+v %v", meta, err)
	}
	if _, _, err := s.ReadMedia("frames", mediaRef(unused).SHA256, now); err == nil {
		t.Fatal("temporary media did not expire")
	}
	status, err := s.EvidenceStatus(mediaRef(selected), now)
	if err != nil || !status.Available {
		t.Fatalf("selected evidence not discoverable: %+v %v", status, err)
	}
	foreign := mediaRef(selected)
	foreign.SourceID = "app:other/frames"
	status, err = s.EvidenceStatus(foreign, now)
	if err != nil || status.Available {
		t.Fatal("foreign reference resolved to local bytes")
	}
	if _, _, err := s.ReadMedia("frames", mediaRef(selected).SHA256, start.Add(31*24*time.Hour)); err == nil {
		t.Fatal("query returned expired media before pruning")
	}
}

func TestMediaQuotaDoesNotInventRetainedAvailability(t *testing.T) {
	s := openTest(t, DefaultLimits())
	config := DefaultMemoryConfig()
	config.MediaMaxBytes = 1 << 20
	config.StagingMaxBytes = 1 << 20
	if err := s.ConfigureMemory(config); err != nil {
		t.Fatal(err)
	}
	refs := []Evidence{}
	for i := 0; i < 10; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, 128<<10)
		if err := s.CacheMedia("frames", payload, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		ref := mediaRef(payload)
		refs = append(refs, ref)
		o := observation(fmt.Sprintf("camera-%d", i), "objects", i, Text("cat"))
		o.Evidence = []Evidence{ref}
		ingest(t, s, o)
	}
	available := 0
	for _, ref := range refs {
		status, err := s.EvidenceStatus(ref, start.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if status.Available {
			available++
		}
	}
	if available != 8 {
		t.Fatalf("media quota retained %d inputs, want 8", available)
	}
	page := timelinePage(t, s, "")
	if len(page.Entries) != 10 {
		t.Fatal("media eviction deleted its historical references")
	}
}

func TestMediaReadChecksDigest(t *testing.T) {
	s := openTest(t, DefaultLimits())
	payload := []byte("original")
	ref := mediaRef(payload)
	if err := s.CacheMedia("frames", payload, start); err != nil {
		t.Fatal(err)
	}
	key, _ := mediaKey("frames", ref.SHA256)
	if err := s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("media_blobs")).Put([]byte(key), []byte("tampered")) }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadMedia("frames", ref.SHA256, start); err == nil {
		t.Fatal("corrupt evidence returned as verified media")
	}
}
