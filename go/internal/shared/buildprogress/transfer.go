// Package buildprogress parses builder output independently of its presentation.
package buildprogress

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var buildContextTransferRe = regexp.MustCompile(`\btransferring context:\s*([0-9]+(?:\.[0-9]+)?)\s*([KMGT]?i?B|[kKmMgGtT]?B)\b`)

// ParseBuildContextTransferBytes returns the byte count from a BuildKit plain
// progress line such as "#4 transferring context: 2B".
func ParseBuildContextTransferBytes(line string) (int64, bool) {
	if len(line) > 512 {
		return 0, false
	}
	m := buildContextTransferRe.FindStringSubmatch(line)
	if m == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	mult, ok := ByteUnitMultiplier(m[2])
	if !ok {
		return 0, false
	}
	return int64(math.Round(value * mult)), true
}

// ByteUnitMultiplier recognizes decimal and binary byte units.
func ByteUnitMultiplier(unit string) (float64, bool) {
	switch strings.ToLower(unit) {
	case "b":
		return 1, true
	case "kb":
		return 1e3, true
	case "kib":
		return 1024, true
	case "mb":
		return 1e6, true
	case "mib":
		return 1024 * 1024, true
	case "gb":
		return 1e9, true
	case "gib":
		return 1024 * 1024 * 1024, true
	case "tb":
		return 1e12, true
	case "tib":
		return 1024 * 1024 * 1024 * 1024, true
	}
	return 0, false
}
