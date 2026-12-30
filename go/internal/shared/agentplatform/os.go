package agentplatform

import "strings"

// OS returns the Go platform for the agent-reported distribution ID.
func OS(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "", "darwin", "ios", "windows", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos", "aix", "plan9", "android", "js", "wasip1":
		return name
	default:
		return "linux"
	}
}
