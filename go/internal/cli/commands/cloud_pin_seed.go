package commands

import (
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// seedPinsFromAssetsBestEffort seeds pins from a verified cloud asset roster,
// deriving the org and cloud host from the auth session that fetched it.
//
// Best-effort by design: this runs after a caller's own fetchCloudAssetsFiltered
// call has already succeeded, so a seeding failure (e.g. an unwritable config
// file) must never fail the command the user actually ran — 'wendy cloud
// discover' must still list devices even if pins cannot be written. Errors are
// therefore swallowed and only surfaced via WENDY_TLS_DEBUG.
func seedPinsFromAssetsBestEffort(auth *config.AuthConfig, assets []*cloudpb.Asset) {
	if auth == nil || len(auth.Certificates) == 0 {
		return
	}
	orgID := auth.Certificates[0].OrganizationID
	if err := (cloudroster.Roster{Legacy: assets}).SeedPins(auth); err != nil {
		debugPinSeed("seeding cloud pins for org %d failed: %v", orgID, err)
	}
}

// debugPinSeed logs only when WENDY_TLS_DEBUG is set, matching the CLI's other
// mTLS/pin diagnostics (see debugClock in device_clock.go).
func debugPinSeed(format string, args ...any) {
	if os.Getenv("WENDY_TLS_DEBUG") != "" {
		fmt.Fprintf(terminaloutput.Stderr, "[pin-seed] "+format+"\n", args...)
	}
}
