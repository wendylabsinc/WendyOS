//go:build windows

package hostmedia

import (
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/wendylabsinc/wendy/go/internal/shared/env"
)

// psDisk is the JSON structure returned by the joined Get-Disk / Get-PhysicalDisk query.
type psDisk struct {
	Number       int    `json:"Number"`
	FriendlyName string `json:"FriendlyName"`
	Size         int64  `json:"Size"`
	BusType      string `json:"BusType"`
	IsSystem     bool   `json:"IsSystem"`
	IsReadOnly   bool   `json:"IsReadOnly"`
	MediaType    string `json:"MediaType"`
}

// All lists all physical drives on Windows using PowerShell Get-Disk.
func All(warnings io.Writer) ([]Drive, error) {
	return listDrivesWindows(false)
}

// External lists removable/USB physical drives on Windows.
func External(warnings io.Writer) ([]Drive, error) {
	return listDrivesWindows(true)
}

func listDrivesWindows(externalOnly bool) ([]Drive, error) {
	// Join Get-Disk with Get-PhysicalDisk to get both logical and physical
	// properties (BusType, IsSystem from Get-Disk; MediaType from Get-PhysicalDisk).
	script := "Get-Disk | ForEach-Object { " +
		"$pd = Get-PhysicalDisk -DeviceNumber $_.Number -ErrorAction SilentlyContinue; " +
		"$mt = if ($pd) { $pd.MediaType } else { 'Unspecified' }; " +
		"[PSCustomObject]@{ Number=$_.Number; FriendlyName=$_.FriendlyName; Size=$_.Size; " +
		"BusType=$_.BusType; IsSystem=$_.IsSystem; IsReadOnly=$_.IsReadOnly; MediaType=$mt } " +
		"} | ConvertTo-Json -Compress"
	out, err := exec.Command(env.PowershellExe(), "-NoProfile", "-Command", script).Output()
	if err != nil {
		return nil, fmt.Errorf("running Get-Disk: %w", err)
	}

	outStr := strings.TrimSpace(string(out))
	if outStr == "" {
		return nil, nil
	}

	// PowerShell returns a single object (not array) when there's only one disk.
	var disks []psDisk
	if strings.HasPrefix(outStr, "[") {
		if err := json.Unmarshal([]byte(outStr), &disks); err != nil {
			return nil, fmt.Errorf("parsing Get-Disk output: %w", err)
		}
	} else {
		var single psDisk
		if err := json.Unmarshal([]byte(outStr), &single); err != nil {
			return nil, fmt.Errorf("parsing Get-Disk output: %w", err)
		}
		disks = []psDisk{single}
	}

	var drives []Drive
	for _, d := range disks {
		if d.IsReadOnly || d.IsSystem {
			continue
		}

		external := isExternalBus(d.BusType)
		if externalOnly {
			// Definitely include USB, SD, and MMC bus types.
			// For other bus types (SCSI, SATA, NVMe, etc.), only include
			// if it looks like a card reader: non-fixed media and the
			// friendly name contains "card reader".
			if !external && !looksLikeCardReader(d) {
				continue
			}
		}

		devPath := fmt.Sprintf(`\\.\PhysicalDrive%d`, d.Number)
		storageType := StorageUnknown
		if strings.EqualFold(d.BusType, "NVMe") {
			storageType = StorageNVMe
		} else if strings.EqualFold(d.BusType, "USB") {
			storageType = StorageUSB
		}
		drives = append(drives, Drive{
			DevicePath:  devPath,
			RawPath:     devPath,
			Name:        d.FriendlyName,
			Size:        humanize.Bytes(uint64(d.Size)),
			SizeBytes:   d.Size,
			IsRemovable: external || looksLikeCardReader(d),
			StorageType: storageType,
			// An SSD reports MediaType "SSD"; SD cards / thumb drives report
			// "Unspecified" or removable. (USB enclosures often report
			// "Unspecified" too, in which case this stays false and the
			// ambiguous-USB prompt resolves it.)
			MediaFixed: strings.EqualFold(d.MediaType, "SSD"),
		})
	}

	return drives, nil
}

// isExternalBus returns true for bus types that indicate a removable/external drive.
func isExternalBus(busType string) bool {
	switch strings.ToUpper(busType) {
	case "USB", "SD", "MMC":
		return true
	default:
		return false
	}
}

// isFixedMedia returns true for media types that are permanently installed
// (SSD, HDD). Returns false for unspecified/removable media (SD cards in
// built-in readers, USB sticks) which often report as "Unspecified".
func isFixedMedia(mediaType string) bool {
	switch strings.ToUpper(mediaType) {
	case "SSD", "HDD":
		return true
	default:
		return false
	}
}

// looksLikeCardReader returns true if a non-USB disk appears to be a
// built-in card reader (e.g., Realtek PCIE readers that report as SCSI).
// This is a heuristic: non-fixed media + name contains "card reader".
func looksLikeCardReader(d psDisk) bool {
	return !isFixedMedia(d.MediaType) &&
		strings.Contains(strings.ToLower(d.FriendlyName), "card reader")
}
