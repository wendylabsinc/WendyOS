//go:build js && wasm

package main

import (
	"crypto/md5" // The NVIDIA flash index uses MD5 for device-side verification.
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/fat32"
)

// Each worker gets its own verified flashpack. Modify its config image only
// after confirmation, then update the digest the Jetson will verify on write.
func provisionFirstBoot(dir, credential string) error {
	const image = "config-partition.fat32.img"
	path := filepath.Join(dir, image)
	index := filepath.Join(dir, "FileToFlash.txt")
	data, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	row := -1
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 12 && fields[2] == image {
			if row >= 0 {
				return fmt.Errorf("ambiguous config partition in flashpack")
			}
			row = i
		}
	}
	if row < 0 {
		return fmt.Errorf("flashpack has no first-boot config partition")
	}
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer img.Close()
	stat, err := img.Stat()
	if err != nil {
		return err
	}
	volume, err := fat32.Read(file.New(img, false), stat.Size(), 0, 512)
	if err != nil {
		return fmt.Errorf("opening first-boot config: %w", err)
	}
	if err := writeEnrollment(volume, credential); err != nil {
		return err
	}
	h := md5.New()
	if _, err = io.Copy(h, io.NewSectionReader(img, 0, stat.Size())); err != nil {
		return err
	}
	fields := strings.Fields(lines[row])
	fields[10] = hex.EncodeToString(h.Sum(nil))
	lines[row] = strings.Join(fields, " ")
	return os.WriteFile(index, []byte(strings.Join(lines, "\n")), 0600)
}

func writeEnrollment(volume *fat32.FileSystem, credential string) error {
	f, err := volume.OpenFile("/acme-enrollment.json", os.O_CREATE|os.O_RDWR|os.O_TRUNC)
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(f, credential)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	stored, err := volume.ReadFile("/acme-enrollment.json")
	if err != nil || string(stored) != credential {
		return fmt.Errorf("could not verify first-boot enrollment on the config partition")
	}
	return nil
}
