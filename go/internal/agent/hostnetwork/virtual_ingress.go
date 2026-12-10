package hostnetwork

import (
	"crypto/sha256"
	"fmt"
	"net"
	"strings"
)

func virtualIngressMarker(owner string) string {
	return fmt.Sprintf("wendy-virtual-ingress:%x", sha256.Sum256([]byte(owner)))
}

// A virtual app accepts external traffic through host sockets and authenticated
// peer relays. Block forwarding straight to its CNI address, including on hosts
// where forwarding was already enabled. The early forwarding dispatcher lets
// the app's exact Internet reply grants run first.
func EnsureVirtualIngressGuard(owner, bridge string, ip net.IP) error {
	if owner == "" || !lanInterfaceName.MatchString(bridge) || ip.To4() == nil || !ip.IsGlobalUnicast() {
		return fmt.Errorf("invalid virtual ingress guard")
	}
	return withForwardingStateLock(func() error {
		if err := InitLANServiceChain(); err != nil {
			return err
		}
		return lanEnsureRule("filter", LANChainName, "-A", []string{
			"-o", bridge, "-d", ip.String() + "/32", "-m", "comment", "--comment", virtualIngressMarker(owner), "-j", "DROP",
		})
	})
}

// Only retire guards after the CNI veth has gone away.
func RevokeVirtualIngressGuard(owner string) error {
	return withForwardingStateLock(func() error {
		out, err := lanIPTables("-t", "filter", "-S", LANChainName)
		if err != nil {
			if exitCode(err) == 1 {
				return nil
			}
			return fmt.Errorf("inspect virtual ingress guard: %w (%s)", err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(strings.ReplaceAll(line, "\"", ""))
			if len(fields) != 12 || fields[0] != "-A" || fields[1] != LANChainName ||
				fields[8] != "--comment" || fields[9] != virtualIngressMarker(owner) {
				continue
			}
			if err := lanRemoveRule("filter", LANChainName, fields[2:]); err != nil {
				return err
			}
		}
		return nil
	})
}
