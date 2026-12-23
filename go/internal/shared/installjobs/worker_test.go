//go:build darwin || linux || windows

package installjobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func TestWorkerMediaWriteBoundary(t *testing.T) {
	const payload = "test image"
	const checked = "download_and_verify download verify"
	const inspected = checked + " probe drives"
	const approved = inspected + " probe writing_media"
	for _, tc := range []struct{ name, calls, wantErr string }{
		{"wrong checksum", checked, "checksum mismatch"},
		{"small plan", checked, "exceeds the target capacity"},
		{"replacement", checked + " probe", "identity changed"},
		{"missing", inspected, "disappeared"},
		{"larger replacement", inspected, "identity changed"},
		{"same model replacement", inspected + " probe", "identity changed"},
		{"cancel enumeration", inspected, "context canceled"},
		{"cancel checkpoint", approved, "context canceled"},
		{"small drive", inspected, "exceeds the target capacity"},
		{"checkpoint", approved, "checkpoint failed"},
		{"write", approved + " write", "write failed"},
		{"image only", approved + " write", ""},
		{"first boot", approved + " write provision", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			record := func(name string) { calls = append(calls, name) }
			path := filepath.Join(t.TempDir(), "image.raw")
			j := &onboarding.Job{
				Target: &onboarding.Target{ID: "selected", Fingerprint: "original"},
				Plan: &onboarding.Plan{
					Target:      &onboarding.Drive{ID: "selected", Capacity: int64(len(payload))},
					ArtifactURL: "pinned", Version: "test", ArtifactSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(payload))),
				},
			}
			current := hostmedia.Drive{DevicePath: "selected", SizeBytes: int64(len(payload))}
			switch tc.name {
			case "wrong checksum":
				j.Plan.ArtifactSHA256 = "wrong"
			case "small plan":
				j.Plan.Target.Capacity--
			case "larger replacement":
				current.SizeBytes++
			case "small drive":
				current.SizeBytes--
			case "missing":
				current.DevicePath = "other"
			}
			probes := 0
			probe := func(context.Context, *onboarding.Job) (*onboarding.Target, error) {
				record("probe")
				probes++
				if tc.name == "replacement" || (tc.name == "same model replacement" && probes > 1) {
					return &onboarding.Target{ID: "selected", Fingerprint: "changed"}, nil
				}
				return j.Target, nil
			}
			checkpoint := func(phase string, beginsWrite bool) error {
				record(phase)
				if tc.name == "cancel checkpoint" && beginsWrite {
					cancel()
				}
				if beginsWrite != (phase == "writing_media") {
					t.Fatalf("unexpected write marker at %s", phase)
				}
				if tc.name == "checkpoint" && beginsWrite {
					return errors.New("checkpoint failed")
				}
				return nil
			}
			worker := Worker{
				Download: func(url, version string) (string, error) {
					record("download")
					if url != "pinned" || version != "test" {
						t.Fatal("download did not use pinned artifact")
					}
					return path, os.WriteFile(path, []byte(payload), 0600)
				},
				Verifying: func() { record("verify") },
				Drives: func() ([]hostmedia.Drive, error) {
					record("drives")
					if tc.name == "cancel enumeration" {
						cancel()
					}
					return []hostmedia.Drive{{DevicePath: "unrelated"}, current}, nil
				},
				Write: func(s *diskimage.Stream, d hostmedia.Drive) error {
					record("write")
					data, err := io.ReadAll(s)
					if err != nil || string(data) != payload || s.UncompressedSize != int64(len(payload)) || d.DevicePath != "selected" {
						t.Fatalf("unexpected image or drive: %v", err)
					}
					if tc.name == "write" {
						return errors.New("write failed")
					}
					return nil
				},
			}
			if tc.name != "image only" {
				worker.Provision = func(d hostmedia.Drive) error {
					record("provision")
					if d.DevicePath != "selected" {
						t.Fatal("provisioning wrong drive")
					}
					return nil
				}
			}
			err := worker.execute(ctx, j, checkpoint, nil, probe)
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantErr)
			}
			if got := strings.Join(calls, " "); got != tc.calls {
				t.Fatalf("got %q, want %q", got, tc.calls)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary image not removed: %v", err)
			}
		})
	}
}

func TestWorkerRecoveryDispatch(t *testing.T) {
	for _, device := range []string{OrinNanoDeviceType, ThorDeviceType} {
		t.Run(device, func(t *testing.T) {
			base := t.TempDir()
			j := &onboarding.Job{ID: "test", Target: &onboarding.Target{}, Options: onboarding.Options{DeviceType: device}, Plan: &onboarding.Plan{Method: "usb-recovery"}}
			ready, called := false, false
			checkpoint := func(phase string, beginsWrite bool) error {
				if phase != "download_and_verify" || beginsWrite {
					t.Fatalf("unexpected checkpoint: %q, %t", phase, beginsWrite)
				}
				ready = true
				return nil
			}
			run := func(cache string) error {
				called = true
				if !ready || cache != filepath.Join(base, "install-jobs", j.ID) {
					t.Fatal("unexpected recovery preparation")
				}
				if st, err := os.Stat(cache); err != nil || !st.IsDir() {
					t.Fatalf("missing recovery directory: %v", err)
				}
				return nil
			}
			var worker Worker
			if device == ThorDeviceType {
				worker.Thor = run
			} else {
				worker.Orin = run
			}
			if err := worker.execute(context.Background(), j, checkpoint, func() (string, error) { return base, nil }, nil); err != nil || !called {
				t.Fatalf("recovery dispatch failed: %v", err)
			}
		})
	}
}
