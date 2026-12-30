//go:build darwin && !ios

package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/fat16"
	"github.com/diskfs/go-diskfs/filesystem/fat32"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/wendylabsinc/wendy/go/internal/shared/mediawrite"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/provision"
)

func temporary(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "disk-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

type simulatedNode struct{ os.FileInfo }

func (simulatedNode) Mode() os.FileMode { return os.ModeCharDevice }

func TestDiskGuards(t *testing.T) {
	now := time.Now()
	job := func() *onboarding.Job {
		drive := &onboarding.Drive{ID: "/dev/disk9", Name: "SD", Capacity: 8 << 30, Removable: true}
		return &onboarding.Job{
			Plan:              &onboarding.Plan{Target: drive, Method: "removable-media", Version: "1", ArtifactURL: "https://example.org/disk", ArtifactSHA256: strings.Repeat("a", 64)},
			Target:            &onboarding.Target{ID: drive.ID, Name: drive.Name, Capacity: drive.Capacity, Removable: true, Identity: "SD", Fingerprint: "test"},
			EraseAuthorizedAt: &now,
		}
	}
	if err := validate(job()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*onboarding.Job){
		"disk0":           func(j *onboarding.Job) { j.Plan.Target.ID = "/dev/disk0"; j.Target.ID = j.Plan.Target.ID },
		"partition":       func(j *onboarding.Job) { j.Plan.Target.ID = "/dev/disk9s1"; j.Target.ID = j.Plan.Target.ID },
		"already started": func(j *onboarding.Job) { j.WriteStartedAt = &now },
		"unauthorized":    func(j *onboarding.Job) { j.EraseAuthorizedAt = nil },
		"missing hash":    func(j *onboarding.Job) { j.Plan.ArtifactSHA256 = "" },
		"missing version": func(j *onboarding.Job) { j.Plan.Version = "" },
		"insecure URL":    func(j *onboarding.Job) { j.Plan.ArtifactURL = "http://example.org/disk" },
		"changed":         func(j *onboarding.Job) { j.Target.Capacity++ },
		"internal":        func(j *onboarding.Job) { j.Target.Removable = false; j.Plan.Target.Removable = false },
	} {
		t.Run(name, func(t *testing.T) {
			j := job()
			change(j)
			if validate(j) == nil {
				t.Fatal("unsafe job accepted")
			}
		})
	}
	t.Run("replacement after review", func(t *testing.T) {
		original := statNode
		t.Cleanup(func() { statNode = original })
		f := temporary(t)
		var generation int64
		statNode = func(path string) (os.FileInfo, error) {
			if path != "/dev/rdisk9" {
				t.Fatalf("unexpected path %q", path)
			}
			info, err := f.Stat()
			if err != nil {
				return nil, err
			}
			info.Sys().(*syscall.Stat_t).Birthtimespec.Sec = generation
			return simulatedNode{info}, nil
		}
		j := job()
		if _, err := Capture(j.Target.ID); err == nil {
			t.Fatal("accepted unknown attachment time")
		}
		generation = 10
		attachment, err := Capture(j.Target.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := attachment.Check(j.Target.ID); err != nil {
			t.Fatal(err)
		}
		generation++
		err = attachment.Install(t.Context(), j, provision.Config{}, func(string) { t.Fatal("entered worker for replacement disk") })
		if err == nil || !strings.Contains(err.Error(), "replaced") || j.WriteStartedAt != nil {
			t.Fatalf("replacement reached installer: %v", err)
		}
	})
	id := "/dev/disk9"
	info := "Device Node: /dev/disk9\nWhole: Yes\nDevice Block Size: 512 Bytes\n"
	if !eligible(info+"Device Location: External", id) || !eligible(info+"Device Location: Internal\nRemovable Media: Removable", id) ||
		eligible(info+"Device Location: Internal\nEjectable: Yes", id) || eligible(info+"Device Location: External", id+"0") {
		t.Fatal("incorrect physical device classification")
	}
	if !mounted("/dev/disk9s1 on /Volumes/BOOT (msdos)", id) || mounted("/dev/disk90s1 on /Volumes/BOOT (msdos)", id) {
		t.Fatal("incorrect mounted device match")
	}
	a, b := temporary(t), temporary(t)
	if _, err := rawNode(a.Name()); err == nil {
		t.Fatal("regular file accepted as raw device")
	}
	x, _ := a.Stat()
	y, _ := b.Stat()
	if sameDevice(x, y) || !sameDevice(x, x) {
		t.Fatal("incorrect descriptor identity")
	}
}

func TestFetch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "test image") }))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fetch(ctx, server.URL, 1024, func(string) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary files after cancellation: %v, %v", entries, err)
	}
	path, err := fetch(t.Context(), server.URL, 1024, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "test image" {
		t.Fatalf("downloaded %q: %v", b, err)
	}
}

func TestBoundedWrites(t *testing.T) {
	image := bytes.Repeat([]byte{23}, 512)
	for _, size := range []int64{0, 10, 1024} {
		if err := writeImage(t.Context(), temporary(t), mediawrite.Attempt{Reader: bytes.NewReader(image), Size: size}, 512, func(string) {}); err == nil {
			t.Fatal("invalid size accepted")
		}
	}
	for _, n := range []int{511, 512, 513} {
		src := bytes.Repeat([]byte{23}, n)
		f := temporary(t)
		err := writeImage(t.Context(), f, mediawrite.Attempt{Reader: bytes.NewReader(src), Size: 512}, 512, func(string) {})
		if (err == nil) != (n == 512) {
			t.Fatalf("source length %d: %v", n, err)
		}
		stat, _ := f.Stat()
		if stat.Size() > 512 {
			t.Fatal("write exceeded image size")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := temporary(t)
	err := copySectors(ctx, f, bytes.NewReader(make([]byte, 8<<20)), 8<<20, func(int64, int64) { cancel() })
	stat, _ := f.Stat()
	if !errors.Is(err, context.Canceled) || stat.Size() != 4<<20 {
		t.Fatalf("cancellation: %v, %v", err, stat)
	}
}

func TestConfigPartition(t *testing.T) {
	const size = 64 << 20
	for _, extended := range []bool{false, true} {
		f := temporary(t)
		sector := func(at int64, kind byte, count int) {
			var s [512]byte
			s[446+4] = kind
			binary.LittleEndian.PutUint32(s[446+8:], 1)
			binary.LittleEndian.PutUint32(s[446+12:], uint32(count))
			s[510], s[511] = 0x55, 0xaa
			if _, err := f.WriteAt(s[:], at); err != nil {
				t.Fatal(err)
			}
		}
		var off int64 = 512
		if extended {
			sector(0, 0x0f, 1+size/512)
			off += 512
		}
		sector(off-512, 0x0c, size/512)
		if err := f.Truncate(off + size); err != nil {
			t.Fatal(err)
		}
		if _, err := fat32.Create(file.New(f, false), size, off, 512, "config", false); err != nil {
			t.Fatal(err)
		}
		if _, err := configPartition(f, off+size-512); err == nil {
			t.Fatal("accepted partition extending beyond image")
		}
		if err := configure(t.Context(), f, off+size, provision.Config{Name: "board-1"}); err != nil {
			t.Fatalf("extended=%v: %v", extended, err)
		}
		fs, err := fat32.Read(file.New(f, true), size, off, 512)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := fs.OpenFile("/wendy.conf", os.O_RDONLY)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(settings)
		settings.Close()
		if err != nil || !strings.Contains(string(b), "name = board-1") {
			t.Fatalf("settings: %q, %v", b, err)
		}
	}
}

func TestGPTConfig(t *testing.T) {
	const off, size, capacity = 1 << 20, 64 << 20, 68 << 20
	f := temporary(t)
	if err := f.Truncate(capacity); err != nil {
		t.Fatal(err)
	}
	table := &gpt.Table{LogicalSectorSize: 512, PhysicalSectorSize: 512, ProtectiveMBR: true, Partitions: []*gpt.Partition{
		{Index: 1, Start: off / 512, End: (off+size)/512 - 1, Type: gpt.LinuxFilesystem, Name: "config"},
	}}
	if err := table.Write(f, capacity); err != nil {
		t.Fatal(err)
	}
	if _, err := fat16.Create(file.New(f, false), size, off, 512, "config", false); err != nil {
		t.Fatal(err)
	}
	if err := configure(t.Context(), f, capacity, provision.Config{Name: "board-1"}); err != nil {
		t.Fatal(err)
	}
	fs, err := fat16.Read(file.New(f, true), size, off, 512)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := fs.OpenFile("/wendy.conf", os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	defer settings.Close()
	b, err := io.ReadAll(settings)
	if err != nil || !strings.Contains(string(b), "name = board-1") {
		t.Fatalf("settings: %q, %v", b, err)
	}
}
