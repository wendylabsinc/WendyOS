//go:build darwin || linux || windows

package commands

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestInstallJobCompressedImageMeasurement(t *testing.T) {
	payload := bytes.Repeat([]byte("wendyos image bytes"), 4096)
	var gz bytes.Buffer
	writer := gzip.NewWriter(&gz)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	z, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressedZstd := z.EncodeAll(payload, nil)
	z.Close()
	for name, compressed := range map[string][]byte{"gzip": gz.Bytes(), "ordinary-zstd": compressedZstd} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "download.img")
			if err := os.WriteFile(path, compressed, 0600); err != nil {
				t.Fatal(err)
			}
			s, err := openMeasuredInstallJobImage(context.Background(), path, int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			if s.UncompressedSize != int64(len(payload)) {
				t.Fatalf("size=%d", s.UncompressedSize)
			}
			data, err := io.ReadAll(s)
			s.Close()
			if err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("stream was not reopened at byte zero: %v", err)
			}
			if s, err := openMeasuredInstallJobImage(context.Background(), path, int64(len(payload)-1)); err == nil {
				s.Close()
				t.Fatal("accepted decompressed image exceeding capacity")
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if s, err := openMeasuredInstallJobImage(ctx, path, int64(len(payload))); err == nil {
				s.Close()
				t.Fatal("measurement ignored cancellation")
			}
		})
	}
}

func TestInstallJobCommandsHaveNoInteractiveFallback(t *testing.T) {
	cmd := newOSInstallCmd()
	for _, sub := range []string{"start", "status", "resume", "__worker"} {
		found, _, err := cmd.Find([]string{"jobs", sub})
		if err != nil || found.Name() != sub {
			t.Fatalf("missing jobs %s", sub)
		}
		if found.RunE == nil {
			t.Fatalf("jobs %s has no execution handler", sub)
		}
	}
	hooks := installationJobHooks()
	if hooks.Ready == nil || hooks.Launch == nil || hooks.Probe == nil || hooks.Verify == nil {
		t.Fatal("installer missing privilege, launcher, probe or verification operation")
	}
	backend := installationJobBackend()
	if backend.Plan == nil || backend.Drives == nil || backend.Start == nil || backend.Status == nil || backend.Resume == nil {
		t.Fatal("incomplete job backend")
	}
	status := newOSInstallJobsCmd()
	status.SetArgs([]string{"status", "--job-root", t.TempDir(), "--job-id", "../../outside"})
	if err := status.Execute(); err == nil || !strings.Contains(err.Error(), "invalid installation job ID") {
		t.Fatalf("status accepted path as job ID: %v", err)
	}
}
