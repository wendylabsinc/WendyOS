// Package nearby combines LAN, USB and authenticated mesh discovery.
package nearby

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

// LANOptions keeps the cache, probe and simulator exclusion policy consistent
// between native scans and CLI pickers.
func LANOptions(probe discovery.LANProber, exclude discovery.LANFilter) discovery.StreamOptions {
	return discovery.StreamOptions{UseCache: true, Prober: probe, Exclude: exclude}
}
