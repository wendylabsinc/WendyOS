//go:build ios || android || (!darwin && !linux && !windows)

package host

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// Recognize vm: selectors on targets without a launcher so they never
// fall through to DNS, a physical device or a cloud connection.
func transport() deviceconnect.Transport { return deviceconnect.New(nil) }

func simulatorBackend() simulator.Backend { return simulator.Backend{} }
