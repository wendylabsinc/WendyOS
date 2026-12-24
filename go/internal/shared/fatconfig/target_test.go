package fatconfig

import (
	"path/filepath"
	"testing"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/wendylabsinc/wendy/go/provision"
)

func TestBareImage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.img")
	d, err := diskfs.Create(path, 33<<20, diskfs.SectorSizeDefault)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateFilesystem(disk.FilesystemSpec{FSType: filesystem.TypeFat32, VolumeLabel: "config"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"previous-name", "board"} {
		if err := Write(t.Context(), path, provision.Config{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	d, err = diskfs.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fs, err := d.GetFilesystem(0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fs.ReadFile("/wendy.conf")
	if err != nil || string(got) != "[device]\nname = board\n" {
		t.Fatalf("incorrect configuration %q (%v)", got, err)
	}
}
