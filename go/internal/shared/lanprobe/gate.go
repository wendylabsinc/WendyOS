package lanprobe

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
)

// PreDialTimeout bounds the liveness check before an agent probe.
const PreDialTimeout = time.Second

// AnyAgentPortAnswers reports whether a TCP connect succeeds on either agent
// port at the addresses addrForPort builds, within PreDialTimeout.
func AnyAgentPortAnswers(ctx context.Context, addrForPort func(port int) string) bool {
	return AnyPortAnswers(ctx, addrForPort, []int{agentdial.DefaultPort, agentdial.DefaultPort + agentdial.MTLSPortOffset}, PreDialTimeout)
}

// AnyPortAnswers reports whether a TCP connect completes within timeout on
// any of ports at the addresses addrForPort builds. A refused or failed dial
// does not count. All are dialed concurrently so a dead peer costs one
// timeout rather than one per port.
func AnyPortAnswers(ctx context.Context, addrForPort func(port int) string, ports []int, timeout time.Duration) bool {
	return linklocal.AnyPortAnswers(ctx, addrForPort, ports, timeout)
}
