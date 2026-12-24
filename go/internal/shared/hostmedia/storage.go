// Package hostmedia inspects available host drives without unmounting or writing them.
package hostmedia

// StorageType identifies the underlying storage protocol of a drive.
type StorageType int

const (
	StorageUnknown StorageType = iota
	StorageNVMe
	StorageUSB
)

// Drive describes physical media as reported by the host.
type Drive struct {
	DevicePath  string // e.g. /dev/disk4
	RawPath     string // e.g. /dev/rdisk4
	Name        string // human-readable name
	Size        string // human-readable size
	SizeBytes   int64  // size in bytes
	IsRemovable bool
	StorageType StorageType // underlying storage protocol
	// MediaFixed is positive evidence that the media is fixed, solid-state
	// (an SSD) rather than removable (an SD card / thumb drive). Used to
	// disambiguate a USB-attached SSD enclosure from an SD-card reader.
	MediaFixed bool
}
