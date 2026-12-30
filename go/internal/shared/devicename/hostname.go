package devicename

import "fmt"

// MaxHostnameLen is the DNS label limit, distinct from installer names.
const MaxHostnameLen = 63

// ValidateHostname validates a device name as a DNS label, mirroring the
// agent-side rule in internal/agent/services/hostname.go.
func ValidateHostname(name string) error {
	if len(name) == 0 {
		return fmt.Errorf("name must not be empty")
	}
	if len(name) > MaxHostnameLen {
		return fmt.Errorf("name must be at most %d characters", MaxHostnameLen)
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z':
			// always ok
		case (c >= '0' && c <= '9') || c == '-':
			if i == 0 {
				return fmt.Errorf("name must start with a lowercase letter")
			}
		default:
			return fmt.Errorf("name may only contain lowercase letters, digits, and hyphens")
		}
	}
	if name[len(name)-1] == '-' {
		return fmt.Errorf("name must not end with a hyphen")
	}
	return nil
}
