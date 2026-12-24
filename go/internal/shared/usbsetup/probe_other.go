//go:build !linux || android

package usbsetup

// PendingInterface is empty on platforms without Linux USB auto-setup.
func PendingInterface() string { return "" }
