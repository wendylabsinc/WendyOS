// Package fatconfig applies Wendy first-boot settings to FAT filesystems.
package fatconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/wendylabsinc/wendy/go/provision"
)

// Target implements provision.Target on an open FAT filesystem. FAT does not
// store POSIX permissions. Keep images with credentials in private storage.
type Target struct{ FS filesystem.FileSystem }

func (t Target) WriteFile(name string, data []byte, _ os.FileMode) error {
	f, err := t.FS.OpenFile("/"+name, os.O_CREATE|os.O_RDWR|os.O_TRUNC)
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return errors.Join(err, f.Close())
}

// Write provisions a bare FAT image without a partition table.
func Write(ctx context.Context, path string, cfg provision.Config) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	d, err := diskfs.Open(path)
	if err != nil {
		return fmt.Errorf("opening config image: %w", err)
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	fs, err := d.GetFilesystem(0)
	if err != nil {
		return fmt.Errorf("reading config filesystem: %w", err)
	}
	return provision.Write(ctx, Target{FS: fs}, cfg, time.Now())
}
