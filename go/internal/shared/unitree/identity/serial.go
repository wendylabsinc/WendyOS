// Package identity validates Unitree device and recording-source identifiers.
package identity

import "strings"

const VideoClock = "UNITREE_RTP_90KHZ/AGENT_RECEIPT"

// ValidSerial accepts a nonempty, bounded printable-ASCII robot identifier.
// Use the same constraint before discovery, connection setup and persistence.
func ValidSerial(serial string) bool {
	if len(serial) == 0 || len(serial) > 128 {
		return false
	}
	for _, r := range serial {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}

// FrontCameraSerial returns the paired Go2 identified by its Wendy Data source.
func FrontCameraSerial(id string) (string, bool) {
	serial, prefix := strings.CutPrefix(id, "unitree:")
	serial, suffix := strings.CutSuffix(serial, ":front")
	return serial, prefix && suffix && ValidSerial(serial)
}
