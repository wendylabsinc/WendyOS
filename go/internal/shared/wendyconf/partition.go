package wendyconf

import (
	"encoding/binary"
	"time"
)

// OwnerKeysFile is the first-boot owner access list.
const OwnerKeysFile = "trusted-keys.json"

// FloorBytes encodes t as the 8-byte big-endian clock_floor payload.
func FloorBytes(t time.Time) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(t.Unix())) //nolint:gosec — install-time timestamps are non-negative
	return buf[:]
}
