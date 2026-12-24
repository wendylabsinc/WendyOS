package devicename

import (
	"net"
	"strings"
)

// NumericHost returns device's host part (the port stripped) and
// whether it is made only of ASCII digits.
func NumericHost(device string) (host string, numeric bool) {
	host = strings.TrimSpace(device)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return "", false
	}
	for _, r := range host {
		if r < '0' || r > '9' {
			return host, false
		}
	}
	return host, true
}
