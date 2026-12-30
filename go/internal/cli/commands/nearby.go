package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/nearby"

// NearbyProbes keeps discovery on the existing pin-aware connection paths.
func NearbyProbes() nearby.Probes {
	return nearby.Probes{Agent: lanProber, SimulatorHostname: askVMHostname}
}
