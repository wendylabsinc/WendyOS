// Package motionlimits shares Go2 watchdog bounds between the gateway and planner.
package motionlimits

import "time"

const MoveLease = 500 * time.Millisecond
const ShortForwardLease = 250 * time.Millisecond
