//go:build linux

package hostmedia

import (
	"encoding/json"
	"fmt"
	"io"
	"os/exec"

	"github.com/dustin/go-humanize"
)

// flexBool unmarshals a JSON value that may be a boolean (true/false) or a
// numeric string ("0"/"1"). Older lsblk versions emit "0"/"1" while newer
// versions (util-linux ≥ 2.37) emit native JSON booleans.
type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	// Try bool first (true / false).
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*f = flexBool(b)
		return nil
	}

	// Fall back to string ("0" / "1").
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("flexBool: cannot unmarshal %s", string(data))
	}
	*f = flexBool(s == "1")
	return nil
}

// LSBLKOutput is the JSON output from lsblk.
type LSBLKOutput struct {
	Blockdevices []LSBLKDevice `json:"blockdevices"`
}

// LSBLKDevice describes a disk or a nested partition returned by lsblk.
type LSBLKDevice struct {
	Name       string        `json:"name"`
	Size       json.Number   `json:"size"`
	Type       string        `json:"type"`
	Removable  flexBool      `json:"rm"`
	Hotplug    flexBool      `json:"hotplug"`
	Transport  string        `json:"tran"`
	Rotational flexBool      `json:"rota"`
	Mountpoint string        `json:"mountpoint"`
	Children   []LSBLKDevice `json:"children"`
}

// All lists external physical drives (USB, SD, hotplug) on Linux.
func All(warnings io.Writer) ([]Drive, error) {
	return listDrivesLinux()
}

// External lists external drives on Linux.
// A drive is considered external when it is removable, hotpluggable, or
// connected via USB/MMC. This intentionally includes USB-attached SSDs
// which report rm=false but are still external.
func External(warnings io.Writer) ([]Drive, error) {
	return listDrivesLinux()
}

func listDrivesLinux() ([]Drive, error) {
	out, err := exec.Command("lsblk", "--json", "--bytes", "-o", "NAME,SIZE,TYPE,RM,HOTPLUG,TRAN,ROTA,MOUNTPOINT").Output()
	if err != nil {
		return nil, fmt.Errorf("running lsblk: %w", err)
	}

	var result LSBLKOutput
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parsing lsblk output: %w", err)
	}

	var drives []Drive
	for _, dev := range result.Blockdevices {
		if dev.Type != "disk" {
			continue
		}
		// Only include external drives: USB or SD card transports, or hotpluggable/removable.
		isExternal := bool(dev.Removable) || bool(dev.Hotplug) ||
			dev.Transport == "usb" || dev.Transport == "mmc"
		if !isExternal {
			continue
		}

		devPath := "/dev/" + dev.Name
		var sizeBytes int64
		if n, err := dev.Size.Int64(); err == nil {
			sizeBytes = n
		}

		storageType := StorageUnknown
		if dev.Transport == "nvme" {
			storageType = StorageNVMe
		} else if dev.Transport == "usb" {
			storageType = StorageUSB
		}
		drives = append(drives, Drive{
			DevicePath: devPath,
			RawPath:    devPath,
			Name:       dev.Name,
			Size:       humanize.Bytes(uint64(sizeBytes)),
			SizeBytes:  sizeBytes,
			// IsRemovable reflects our external-ness predicate so downstream code
			// sees the same classification used to include this device.
			IsRemovable: isExternal,
			StorageType: storageType,
			// Non-removable, non-rotational media is an SSD, not an SD card or
			// thumb drive (both report RM=1).
			MediaFixed: !bool(dev.Removable) && !bool(dev.Rotational),
		})
	}

	return drives, nil
}
