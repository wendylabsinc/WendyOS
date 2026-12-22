package vm

import (
	"fmt"
	"net"
	"strconv"
)

// MatchAgentEndpoint identifies a running VM from a complete agent endpoint.
// An explicit name must still own that endpoint. A tunnel to another host
// can use the same loopback port and must not be mistaken for a local VM.
func MatchAgentEndpoint(name, address string, viaTunnel bool, statusesFn func() ([]Status, error)) (string, error) {
	// A named VM never becomes an ordinary localhost device just because it
	// stopped during a build. Also refuse a reused endpoint owned by another
	// VM, instead of redirecting a push or port forward to that new owner.
	if name == "" && viaTunnel {
		return "", nil
	}
	host, portString, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		if name != "" {
			return "", fmt.Errorf("VM %q has an invalid agent endpoint %q", name, address)
		}
		return "", nil
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		if name != "" {
			return "", fmt.Errorf("VM %q has an invalid agent endpoint %q", name, address)
		}
		return "", nil
	}
	statuses, err := statusesFn()
	if err != nil {
		return "", err
	}
	for _, st := range statuses {
		if name != "" && st.Name != name {
			continue
		}
		if st.Running && st.State.NetMode == NetUser && st.State.AgentPort != 0 &&
			(port == st.State.AgentPort || port == st.State.AgentPort+1) {
			return st.Name, nil
		}
	}
	if name != "" {
		return "", fmt.Errorf("VM %q is no longer running at %s; reconnect to vm:%s before deploying", name, address, name)
	}
	return "", nil
}
