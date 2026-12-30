//go:build darwin && !ios

package hostmedia

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInventoryFiltersInternalDisksAndRetainsCardReaders(t *testing.T) {
	// Make only this synthetic diskutil available, including to child processes.
	path := t.TempDir()
	t.Setenv("PATH", path)
	const script = `#!/bin/sh
case "$*" in
 "list external physical") echo "/dev/disk90 (external, physical):" ;;
 "list internal physical")
    if [ "$FAIL_INTERNAL" = yes ]; then exit 1; fi
    echo "/dev/disk90 (external, physical):"
    echo "/dev/disk91 (internal, physical):"
    echo "/dev/disk92 (internal, physical):" ;;
 "info /dev/disk90")
    echo "Device / Media Name: External SSD"
    echo "Disk Size: 31.9 GB (31,914,983,424 Bytes)"
    echo "Protocol: USB"
    echo "Removable Media: Fixed"
    echo "Solid State: Yes" ;;
 "info /dev/disk91") echo "Removable Media: Fixed" ;;
 "info /dev/disk92") echo "Removable Media: Removable" ;;
 *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(path, "diskutil"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_INTERNAL", "no")
	var warnings bytes.Buffer
	drives, err := All(&warnings)
	if err != nil || len(drives) != 2 || warnings.Len() != 0 {
		t.Fatalf("drives = %+v, warnings = %q, error = %v", drives, warnings.String(), err)
	}
	if d := drives[0]; d.DevicePath != "/dev/disk90" || d.RawPath != "/dev/rdisk90" || !d.IsRemovable || !d.MediaFixed || d.StorageType != StorageUSB || d.SizeBytes != 31914983424 || d.Name != "External SSD" {
		t.Fatalf("external disk metadata = %+v", d)
	}
	if d := drives[1]; d.DevicePath != "/dev/disk92" || !d.IsRemovable {
		t.Fatalf("built-in reader = %+v", d)
	}
	t.Setenv("FAIL_INTERNAL", "yes")
	drives, err = External(&warnings)
	if err != nil || len(drives) != 1 || !strings.Contains(warnings.String(), "failed to list internal physical disks") {
		t.Fatalf("partial inventory = %+v, warnings = %q, error = %v", drives, warnings.String(), err)
	}
}
