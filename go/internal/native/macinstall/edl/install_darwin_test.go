//go:build darwin && !ios

package edl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/edlflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
	"github.com/wendylabsinc/wendy/go/osimage"
	"github.com/wendylabsinc/wendy/go/provision"
)

func TestEDLRequiresExactlyOneIdentifiableDevice(t *testing.T) {
	d := qdl.DeviceInfo{Serial: "A123", Bus: 1, Address: 2}
	for _, list := range [][]qdl.DeviceInfo{nil, {d, d}, {{Bus: 1, Address: 2}}, {{Serial: " "}}} {
		if got, err := singleDevice(list); err == nil {
			t.Errorf("accepted %+v as %+v", list, got)
		}
	}
	if got, err := singleDevice([]qdl.DeviceInfo{d}); err != nil || got != d {
		t.Fatalf("single target = %+v, %v", got, err)
	}
}

func TestEDLRejectsUnknownOrMismatchedChip(t *testing.T) {
	if _, err := Plan(t.Context(), "unknown", ""); err == nil {
		t.Fatal("accepted unsupported board")
	}
	for _, tc := range []struct {
		board, storage string
		chip           uint32
	}{
		{"dragonwing-iq-8275", qdl.StorageUFS, 0x002e70e1},
		{"dragonwing-iq-9075", qdl.StorageUFS, 0x002eb0e1},
		{"arduino-uno-q", qdl.StorageEMMC, 0x001c80e1},
	} {
		b, err := edlflash.Lookup(tc.board)
		if err != nil || b.Storage != tc.storage {
			t.Fatalf("lookup %s: %+v, %v", tc.board, b, err)
		}
		for _, id := range []uint32{0, 1, 0x002e70e1, 0x002eb0e1, 0x001c80e1} {
			err := verifyChip(b, qdl.ChipID{MsmID: id})
			if (err == nil) != (id == tc.chip) {
				t.Errorf("%s and %#x: %v", tc.board, id, err)
			}
		}
	}
}

func TestEDLCancellationBeforeUSB(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Plan(ctx, edlflash.IQ8275.DeviceType, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := new(Installation).Install(ctx, provision.Config{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestEDLChecksSizeAndDigestBeforeExtraction(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "flash/rawprogram0.xml", Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(buf.Bytes())
	}))
	defer srv.Close()
	size := int64(buf.Len())
	sum := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	for _, tc := range []struct {
		size int64
		sum  string
		ok   bool
	}{
		{size + 1, sum, false}, {size - 1, sum, false}, {size, strings.Repeat("0", 64), false}, {size, sum, true},
	} {
		dir := t.TempDir()
		got, err := prepareBundle(t.Context(), dir, osimage.EDLBundle{URL: srv.URL, SizeBytes: tc.size, Checksum: tc.sum}, func(string) {})
		want := filepath.Join(dir, "extracted", "flash")
		if tc.ok {
			if err != nil || got != want {
				t.Fatalf("verified release: %s, %v", got, err)
			}
		} else if _, statErr := os.Stat(want); err == nil || !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unverified bundle reached extraction: %v, %v", err, statErr)
		}
	}
}

func TestEDLProgressWaitsForAcknowledgement(t *testing.T) {
	var updates []string
	progress := percentage("Writing", func(s string) { updates = append(updates, s) })
	for _, n := range []int64{0, 1, 1, 2, 2} {
		progress(n, 2)
	}
	if got := strings.Join(updates, ", "); got != "Writing · 50%, Writing · 99%" {
		t.Fatal(got)
	}
}
