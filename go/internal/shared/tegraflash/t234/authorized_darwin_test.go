//go:build darwin && !ios

package t234

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthorizedDiskIdentity(t *testing.T) {
	original := scanUMSDisks
	t.Cleanup(func() { scanUMSDisks = original })
	dir := t.TempDir()
	blob, media := filepath.Join(dir, "input"), filepath.Join(dir, "media")
	payload := bytes.Repeat([]byte{0x5a}, 512)
	if err := os.WriteFile(blob, payload, 0600); err != nil {
		t.Fatal(err)
	}
	blank := make([]byte, 1024)
	if err := os.WriteFile(media, blank, 0600); err != nil {
		t.Fatal(err)
	}
	disk := UMSDisk{Vendor: FlashpkgVendor, Serial: "1234abcd", PortPath: "1-2", RawPath: "simulated"}
	scanUMSDisks = func() ([]UMSDisk, error) { return []UMSDisk{disk}, nil }
	s := &Stage2{PortPath: disk.PortPath, Session: disk.Serial}
	request := HelperRequest{Writer: WriterOptions{Device: disk.RawPath, Blob: blob}}
	var opened int
	s.UseAuthorizedDisks(func(context.Context, string) (*os.File, error) {
		opened++
		if opened == 1 {
			disk.Serial = "abcd1234"
		}
		return os.OpenFile(media, os.O_RDWR, 0)
	})
	if err := s.RunHelper(t.Context(), request, nil); err == nil {
		t.Fatal("disk replacement during authorization was accepted")
	}
	if err := s.RunHelper(t.Context(), request, nil); err == nil || opened != 1 {
		t.Fatal("opened a device from another session")
	}
	if got, err := os.ReadFile(media); err != nil || !bytes.Equal(got, blank) {
		t.Fatal("modified a replacement disk")
	}
	disk.Serial = s.Session
	disk.PortPath = "2-3"
	if err := s.RunHelper(t.Context(), request, nil); err == nil || opened != 1 {
		t.Fatal("accepted a different USB port")
	}
	disk.PortPath = s.PortPath
	s.Session = ""
	if err := s.RunHelper(t.Context(), request, nil); err == nil || opened != 1 {
		t.Fatal("allowed write before identity verification")
	}
	s.Session = disk.Serial
	if err := s.RunHelper(t.Context(), request, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(media); err != nil || !bytes.Equal(got[:512], payload) {
		t.Fatal("authorized descriptor did not receive the payload")
	}
	dump := filepath.Join(dir, "readback")
	if err := s.RunHelper(t.Context(), HelperRequest{Writer: WriterOptions{Device: disk.RawPath, DumpTo: dump, DumpBytes: 512}}, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dump); err != nil || !bytes.Equal(got, payload) {
		t.Fatal("incorrect readback")
	}
}

// TestStopRootfsWrite uses the in-process writer on a file. Only disk
// discovery, descriptor authorization and the host handoff are simulated.
func TestStopRootfsWrite(t *testing.T) {
	for _, partial := range []bool{true, false} {
		name := "after commit"
		if partial {
			name = "first progress"
		}
		t.Run(name, func(t *testing.T) {
			withFastUMSPoll(t)
			withPollingMissing(t, false)
			dir := t.TempDir()
			layout := filepath.Join(dir, "initrd-flash.xml")
			xml := `<partition_layout version="01.00.0000"><device type="external" instance="0" sector_size="512">
<partition name="APP" id="1" type="data"><allocation_policy>sequential</allocation_policy><filesystem_type>basic</filesystem_type><size>4194304</size><allocation_attribute>8</allocation_attribute><filename>first</filename></partition>
<partition name="data" id="2" type="data"><allocation_policy>sequential</allocation_policy><filesystem_type>basic</filesystem_type><size>4194304</size><allocation_attribute>8</allocation_attribute><filename>second</filename></partition>
</device></partition_layout>`
			path := filepath.Join(dir, "media")
			blank := bytes.Repeat([]byte{0x5a}, 12<<20)
			for file, data := range map[string][]byte{layout: []byte(xml), path: blank, filepath.Join(dir, "first"): []byte("first"), filepath.Join(dir, "second"): []byte("second")} {
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			plan, err := LoadXMLPlan(layout, dir, "nvme0n1")
			if err != nil {
				t.Fatal(err)
			}
			disk := UMSDisk{Vendor: RootfsLUNVendor, PortPath: "1-3", Serial: "12345678", DevPath: "simulated", RawPath: "raw", SizeBytes: int64(len(blank))}
			ejected := false
			withUMSScan(t, func() ([]UMSDisk, error) {
				if ejected {
					return nil, nil
				}
				return []UMSDisk{disk}, nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stage := &Stage2{Out: io.Discard, USBMode: USBModeSingle, PortPath: disk.PortPath, Session: disk.Serial, Plan: plan, LayoutPath: layout, ImagesDir: dir}
			stage.UseAuthorizedDisks(func(context.Context, string) (*os.File, error) { return os.OpenFile(path, os.O_RDWR, 0) })
			helper := stage.RunHelper
			unmounts := 0
			stage.RunHelper = func(c context.Context, r HelperRequest, progress func(int64, int64)) error {
				if r.Writer.WritePlan {
					err := helper(c, r, func(done, total int64) {
						progress(done, total)
						if partial {
							cancel()
						}
					})
					if !partial {
						cancel()
					}
					return err
				}
				if unmounts > 0 {
					if _, ok := c.Deadline(); !ok || c.Err() != nil {
						t.Fatal("cleanup needs a fresh bounded context")
					}
				}
				switch {
				case r.Unmount:
					unmounts++
				case r.Eject:
					ejected = true
				default:
					t.Fatalf("unexpected helper request %+v", r)
				}
				return nil
			}
			err = stage.WriteRootfsDevice(ctx)
			if unmounts != 2 || ejected == partial {
				t.Fatalf("unmounts %d eject %v err %v", unmounts, ejected, err)
			}
			if partial {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("stop returned %v", err)
				}
				start := plan.Partitions[0].StartSector * sectorSize
				clear(blank[start : start+sectorSize])
				copy(blank[start:], "first")
				got, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(got, blank) {
					t.Fatalf("expected exactly one written sector: %v", readErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
