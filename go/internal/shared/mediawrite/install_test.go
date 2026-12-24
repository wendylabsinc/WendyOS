package mediawrite

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
)

func testSource() Source {
	return Source{Stream: &diskimage.Stream{ReadCloser: io.NopCloser(strings.NewReader("data")), UncompressedSize: 4}, MapPath: "image.bmap"}
}

func TestInstallStopsBeforeWriting(t *testing.T) {
	for _, stage := range []string{"check", "capacity", "prepare", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			refused := errors.New("refused")
			i := Installer{Capacity: 4, Check: func(*GPT) error {
				if stage == "check" {
					return refused
				}
				return nil
			},
				Prepare: func() error {
					switch stage {
					case "cancel":
						cancel()
						return nil
					case "prepare":
						return refused
					}
					t.Fatal("premature unmount")
					return nil
				}, Write: func(Attempt) error { t.Fatal("unexpected write"); return nil }}
			if stage == "capacity" {
				i.Capacity = 3
			}
			if _, err := i.Install(ctx, testSource()); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestInstallNeverRepeatsUnsafeWrite(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, os.ErrPermission, errors.New("device: short write"), &StopError{Err: errors.New("relocation failed")}} {
		t.Run(failure.Error(), func(t *testing.T) {
			i := Installer{Capacity: 4, Prepare: func() error { return nil }, Write: func(Attempt) error { return failure },
				Reopen: func(context.Context) (*diskimage.Stream, error) { t.Fatal("unsafe fallback"); return nil, nil }}
			if _, err := i.Install(t.Context(), testSource()); !errors.Is(err, failure) {
				t.Fatal(err)
			}
		})
	}
}

func TestInstallSingleVerifiedRetry(t *testing.T) {
	for _, mode := range []string{"ok", "corrupt", "cancel", "oversize", "failed", "plain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			primary, second := errors.New("range checksum"), errors.New("second failure")
			src := testSource()
			if mode == "plain" {
				src.MapPath = ""
			}
			path := t.TempDir() + "/image.img"
			if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
			var reopened *os.File
			writes, checks, prepares := 0, 0, 0
			i := Installer{Capacity: 4, Check: func(*GPT) error { checks++; return nil }, Prepare: func() error { prepares++; return nil },
				Write: func(a Attempt) error {
					writes++
					b, err := io.ReadAll(a.Reader)
					if err != nil || string(b) != "data" || a.Total != 4 || a.Size != 4 {
						t.Fatalf("data %q, %+v: %v", b, a, err)
					}
					if writes == 1 {
						return primary
					}
					if writes > 2 || a.MapPath != "" || a.SeekablePath != "" || a.RetryCause != primary {
						t.Fatal(a)
					}
					if mode == "failed" {
						return second
					}
					return nil
				},
				Reopen: func(context.Context) (*diskimage.Stream, error) {
					if mode == "plain" {
						t.Fatal("retried plain image")
					}
					if mode == "corrupt" {
						return nil, second
					}
					f, err := os.Open(path)
					if err != nil {
						return nil, err
					}
					reopened = f
					if mode == "cancel" {
						cancel()
					}
					size := int64(4)
					if mode == "oversize" {
						size++
					}
					return &diskimage.Stream{ReadCloser: f, UncompressedSize: size}, nil
				}}
			total, err := i.Install(ctx, src)
			if prepares != 1 {
				t.Fatal(prepares)
			}
			if reopened != nil {
				if _, e := reopened.Stat(); !errors.Is(e, os.ErrClosed) {
					t.Fatal("fallback stream not closed")
				}
			}
			if mode == "ok" {
				if err != nil || writes != 2 || checks != 2 || total != 4 {
					t.Fatalf("writes=%d checks=%d total=%d error=%v", writes, checks, total, err)
				}
				return
			}
			if !errors.Is(err, primary) {
				t.Fatal(err)
			}
			if mode == "plain" {
				if writes != 1 {
					t.Fatal(writes)
				}
				return
			}
			var combined *WriteError
			if !errors.As(err, &combined) || combined.Retried != (mode == "failed") || (writes == 2) != combined.Retried {
				t.Fatalf("writes=%d err=%v", writes, err)
			}
			if (mode == "failed" || mode == "corrupt") && !errors.Is(err, second) {
				t.Fatal(err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

// staleGPTDrive acknowledges writes but keeps returning the original header.
type staleGPTDrive struct{ *os.File }

func (staleGPTDrive) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }

func TestInstallStopsAfterGPTReadbackFailure(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "drive")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	table := gpt.Table{Partitions: []*gpt.Partition{{Index: 1, Start: 2048, End: 4095, Type: gpt.LinuxFilesystem}}}
	if err := table.Write(f, 4<<20); err != nil {
		t.Fatal(err)
	}
	writes := 0
	i := Installer{Capacity: 8 << 20, Prepare: func() error { return nil },
		Write: func(a Attempt) error {
			writes++
			return RelocateGPT(staleGPTDrive{f}, 8<<20)
		},
		Reopen: func(context.Context) (*diskimage.Stream, error) { t.Fatal("unsafe fallback"); return nil, nil }}
	_, err = i.Install(t.Context(), testSource())
	var stop *StopError
	if writes != 1 || !errors.As(err, &stop) || !strings.Contains(err.Error(), "does not read back") {
		t.Fatalf("writes = %d, err = %v", writes, err)
	}
}
