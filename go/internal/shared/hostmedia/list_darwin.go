//go:build darwin

package hostmedia

import (
	"bufio"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// All lists external physical drives (NVMe, USB, SD cards) on macOS.
func All(warnings io.Writer) ([]Drive, error) {
	return listDrivesText(warnings)
}

// External uses diskutil to find external removable drives on macOS.
func External(warnings io.Writer) ([]Drive, error) {
	return listDrivesText(warnings)
}

// listDrivesText parses the text output of `diskutil list external physical`
// and `diskutil list internal physical` to find writable external/removable
// drives. It checks both external and internal physical disks because built-in
// SD card readers present media as internal on macOS.
func listDrivesText(warnings io.Writer) ([]Drive, error) {
	out, err := exec.Command("diskutil", "list", "external", "physical").Output()
	if err != nil {
		return nil, fmt.Errorf("running diskutil: %w", err)
	}

	seen := make(map[string]bool)
	drives := parseDiskutilOutput(out, seen, true)

	// Also check internal physical disks for removable media
	// (e.g., built-in SD card readers show as "internal" on macOS).
	internalOut, err := exec.Command("diskutil", "list", "internal", "physical").CombinedOutput()
	if err != nil {
		// Surface a warning instead of silently ignoring the failure so that
		// users can diagnose missing drives (e.g., SD cards in built-in readers).
		if warnings != nil {
			fmt.Fprintf(warnings, "warning: failed to list internal physical disks with diskutil: %v\n", err)
		}
	} else {
		for _, d := range parseDiskutilOutput(internalOut, seen, false) {
			if d.IsRemovable {
				drives = append(drives, d)
			}
		}
	}

	return drives, nil
}

// parseDiskutilOutput extracts drive entries from diskutil list output.
// When isExternal is true, all drives are marked removable. When false,
// removability is determined from diskutil info (Removable Media / Ejectable).
func parseDiskutilOutput(out []byte, seen map[string]bool, isExternal bool) []Drive {
	var drives []Drive
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := scanner.Text()
		// Lines like: /dev/disk4 (external, physical):
		if !strings.HasPrefix(line, "/dev/disk") {
			continue
		}

		parts := strings.SplitN(line, " ", 2)
		devPath := strings.TrimSuffix(parts[0], ":")
		if seen[devPath] {
			continue
		}
		seen[devPath] = true
		rawPath := strings.Replace(devPath, "/dev/disk", "/dev/rdisk", 1)

		// Get disk info for size, name, and removability.
		info, infoErr := GetDiskInfo(devPath)
		name := devPath
		size := ""
		var sizeBytes int64
		removable := isExternal
		storageType := StorageUnknown
		if infoErr == nil {
			if info.Name != "" {
				name = info.Name
			}
			size = info.size
			sizeBytes = info.SizeBytes
			if !isExternal {
				removable = info.removable || info.ejectable
			}
			if strings.EqualFold(info.protocol, "nvme") {
				storageType = StorageNVMe
			} else if strings.EqualFold(info.protocol, "usb") {
				storageType = StorageUSB
			}
		}

		drives = append(drives, Drive{
			DevicePath:  devPath,
			RawPath:     rawPath,
			Name:        name,
			Size:        size,
			SizeBytes:   sizeBytes,
			IsRemovable: removable,
			StorageType: storageType,
			// "Removable Media: Fixed" + "Solid State: Yes" is an SSD, not an
			// SD card (which reports removable media).
			MediaFixed: infoErr == nil && !info.removable && info.solidState,
		})
	}
	return drives
}

// DiskInfo contains the device metadata reported by diskutil.
type DiskInfo struct {
	Name       string
	size       string
	SizeBytes  int64
	removable  bool   // "Removable Media: Removable"
	ejectable  bool   // "Ejectable: Yes"
	protocol   string // "Protocol:" field, e.g. "NVMe", "USB"
	solidState bool   // "Solid State: Yes"
}

// GetDiskInfo reads metadata for a single disk without opening the raw device.
func GetDiskInfo(devPath string) (*DiskInfo, error) {
	out, err := exec.Command("diskutil", "info", devPath).Output()
	if err != nil {
		return nil, err
	}

	info := &DiskInfo{}
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "Disk Size:") {
			info.size = strings.TrimSpace(strings.TrimPrefix(line, "Disk Size:"))
			// Parse byte count from e.g. "31.9 GB (31,914,983,424 Bytes)..."
			if start := strings.Index(info.size, "("); start != -1 {
				if end := strings.Index(info.size[start:], " Bytes"); end != -1 {
					// Keep digits only: the thousands separator follows the locale.
					rawBytes := strings.Map(func(r rune) rune {
						if r >= '0' && r <= '9' {
							return r
						}
						return -1
					}, info.size[start+1:start+end])
					fmt.Sscanf(rawBytes, "%d", &info.SizeBytes)
				}
			}
		}
		if strings.HasPrefix(line, "Device / Media Name:") {
			info.Name = strings.TrimSpace(strings.TrimPrefix(line, "Device / Media Name:"))
		}
		if strings.HasPrefix(line, "Removable Media:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "Removable Media:"))
			info.removable = strings.HasPrefix(strings.ToLower(val), "removable")
		}
		if strings.HasPrefix(line, "Ejectable:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "Ejectable:"))
			info.ejectable = strings.EqualFold(val, "yes")
		}
		if strings.HasPrefix(line, "Protocol:") {
			info.protocol = strings.TrimSpace(strings.TrimPrefix(line, "Protocol:"))
		}
		if strings.HasPrefix(line, "Solid State:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "Solid State:"))
			info.solidState = strings.EqualFold(val, "yes")
		}
	}
	return info, nil
}
