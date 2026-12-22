package linklocal

import (
	"context"
	"net"
	"time"
)

// AnyPortAnswers reports whether a TCP connect completes within timeout on
// any of ports at the addresses addrForPort builds. A refused or failed dial
// does not count. All are dialed concurrently so a dead peer costs one
// timeout rather than one per port.
func AnyPortAnswers(ctx context.Context, addrForPort func(port int) string, ports []int, timeout time.Duration) bool {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	answered := make(chan bool, len(ports))
	for _, port := range ports {
		go func(port int) {
			conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", addrForPort(port))
			if err != nil {
				answered <- false
				return
			}
			conn.Close()
			answered <- true
		}(port)
	}
	for range ports {
		if <-answered {
			return true
		}
	}
	return false
}
