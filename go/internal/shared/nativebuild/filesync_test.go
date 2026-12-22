package nativebuild

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// ---- buildLocalManifest tests ----

func TestBuildLocalManifest_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	entries, err := buildLocalManifest(t.Context(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected empty manifest, got %d entries", len(entries))
	}
}

func TestBuildLocalManifest_SingleFile(t *testing.T) {
	dir := t.TempDir()
	content := []byte("hello world")
	if err := os.WriteFile(filepath.Join(dir, "app.bin"), content, 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	entries, err := buildLocalManifest(t.Context(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.Path != "app.bin" {
		t.Errorf("Path = %q, want %q", e.Path, "app.bin")
	}
	if e.Size != int64(len(content)) {
		t.Errorf("Size = %d, want %d", e.Size, len(content))
	}
	wantHash := sha256Bytes(content)
	if !bytes.Equal(e.Sha256, wantHash) {
		t.Errorf("SHA256 = %x, want %x", e.Sha256, wantHash)
	}
	if len(e.Sha256) != sha256.Size {
		t.Errorf("SHA256 length = %d, want %d", len(e.Sha256), sha256.Size)
	}
	if e.Mode != 0o755 {
		t.Errorf("Mode = %o, want 0755", e.Mode)
	}
}

func TestBuildLocalManifest_NestedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "models", "v1"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models", "v1", "weights.bin"), []byte("w"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	entries, err := buildLocalManifest(t.Context(), dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	paths := make(map[string]bool)
	for _, e := range entries {
		paths[e.Path] = true
		if len(e.Sha256) != sha256.Size {
			t.Fatalf("SHA256 length for %s = %d, want %d", e.Path, len(e.Sha256), sha256.Size)
		}
	}
	for _, want := range []string{"models/v1/weights.bin", "config.json"} {
		if !paths[want] {
			t.Errorf("missing path %q in manifest", want)
		}
	}
}

// ---- diffManifests tests ----

func TestDiffManifests_Identical(t *testing.T) {
	local := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{
		{Path: "app", Sha256: sha256Bytes([]byte("app")), Size: 10, Mode: 0o755},
		{Path: "config.json", Sha256: sha256Bytes([]byte("config")), Size: 5, Mode: 0o644},
	}}
	remote := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{
		{Path: "app", Sha256: sha256Bytes([]byte("app")), Size: 10, Mode: 0o755},
		{Path: "config.json", Sha256: sha256Bytes([]byte("config")), Size: 5, Mode: 0o644},
	}}
	result := diffManifests(local, remote)
	if len(result.contentTransfers) != 0 || len(result.modeOnly) != 0 || len(result.staleRemote) != 0 {
		t.Errorf("expected empty diff for identical manifests, got %+v", result)
	}
}

func TestDiffManifests_ModeOnlyChangeSeparated(t *testing.T) {
	sharedHash := sha256Bytes([]byte("same"))
	local := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{{
		Path: "app", Sha256: sharedHash, Size: 4, Mode: 0o755,
	}}}
	remote := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{{
		Path: "app", Sha256: sharedHash, Size: 4, Mode: 0o644,
	}}}

	result := diffManifests(local, remote)
	if len(result.contentTransfers) != 0 {
		t.Fatalf("expected no content transfer, got %v", result.contentTransfers)
	}
	if len(result.modeOnly) != 1 {
		t.Fatalf("expected 1 mode-only change, got %d", len(result.modeOnly))
	}
	if result.modeOnly[0].path != "app" {
		t.Fatalf("mode-only path = %q, want %q", result.modeOnly[0].path, "app")
	}
	if result.modeOnly[0].oldMode != 0o644 || result.modeOnly[0].newMode != 0o755 {
		t.Fatalf("mode-only modes = %04o -> %04o, want 0644 -> 0755", result.modeOnly[0].oldMode, result.modeOnly[0].newMode)
	}
}

func TestDiffManifests_SortsOperationsDeterministically(t *testing.T) {
	local := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{
		{Path: "c.bin", Sha256: sha256Bytes([]byte("new-c")), Size: 5, Mode: 0o644},
		{Path: "a.bin", Sha256: sha256Bytes([]byte("same-a")), Size: 6, Mode: 0o755},
		{Path: "b.bin", Sha256: sha256Bytes([]byte("new-b")), Size: 5, Mode: 0o644},
	}}
	remote := &agentpb.FileSyncManifest{Files: []*agentpb.FileSyncEntry{
		{Path: "stale.bin", Sha256: sha256Bytes([]byte("stale")), Size: 5, Mode: 0o644},
		{Path: "b.bin", Sha256: sha256Bytes([]byte("old-b")), Size: 5, Mode: 0o644},
		{Path: "a.bin", Sha256: sha256Bytes([]byte("same-a")), Size: 6, Mode: 0o644},
	}}

	result := diffManifests(local, remote)
	if got, want := result.contentTransfers, []string{"b.bin", "c.bin"}; !slices.Equal(got, want) {
		t.Fatalf("contentTransfers = %v, want %v", got, want)
	}
	if len(result.modeOnly) != 1 || result.modeOnly[0].path != "a.bin" {
		t.Fatalf("modeOnly = %+v, want a.bin", result.modeOnly)
	}
	if got, want := result.staleRemote, []string{"stale.bin"}; !slices.Equal(got, want) {
		t.Fatalf("staleRemote = %v, want %v", got, want)
	}
}

func sha256Bytes(data []byte) []byte {
	h := sha256.Sum256(data)
	return h[:]
}
