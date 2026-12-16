//go:build linux

package localmesh

import (
	"context"
	"strconv"
	"strings"
)

const ingressOwner = "wendy-mesh-ingress"

// Insert the deny rule first, before the first peer TUN is created. Every
// exception is limited to the node's own /128. Sharing owns its shorter-lived
// lease control, DNS and encapsulation exceptions above this policy.
func ingressRules(address string, agentPort uint16) [][]string {
	rules := [][]string{{"-j", "DROP"}}
	allow := func(args ...string) {
		r := append([]string{"-d", address + "/128"}, args...)
		rules = append(rules, append(r, "-j", "ACCEPT"))
	}
	// Only replies to local flows. New inbound traffic always needs a
	// service or live lease rule, including after a lease is revoked.
	for _, proto := range []string{"tcp", "udp"} {
		allow("-p", proto, "-m", "conntrack", "--ctstate", "ESTABLISHED", "--ctdir", "REPLY")
	}
	for _, kind := range []string{"1", "2", "3", "4", "128", "129"} {
		allow("-p", "ipv6-icmp", "--icmpv6-type", kind)
	}
	allow("-p", "udp", "--dport", strconv.Itoa(AppSessionPort))
	allow("-p", "tcp", "--dport", strconv.Itoa(AppSessionTLSPort))
	if agentPort != 0 {
		allow("-p", "tcp", "--dport", strconv.Itoa(int(agentPort)))
	}
	for i, r := range rules {
		rules[i] = append([]string{"-i", peerInterfacePrefix + "+", "-m", "comment", "--comment", ingressOwner}, r...)
	}
	return rules
}

func ingressCommand(args ...string) ([]byte, error) {
	return policyCommand(context.Background(), "ip6tables", append([]string{"-w", "3", "-t", "filter"}, args...)...)
}

func (k *Kernel) installIngress(port uint16) error {
	k.ingress = true
	for _, r := range ingressRules(k.device.MeshAddress().String(), port) {
		if _, err := ingressCommand(append([]string{"-I", "INPUT", "1"}, r...)...); err != nil {
			return err
		}
	}
	return nil
}

// A prior process may have had a different identity or agent port. Delete
// only tagged rules, in listing order so the fallback drop goes last.
func reclaimIngress() error {
	out, err := ingressCommand("-S", "INPUT")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "-A" || fields[1] != "INPUT" || !strings.Contains(line, " -i "+peerInterfacePrefix+"+ ") {
			continue
		}
		for i := 2; i+1 < len(fields); i++ {
			if fields[i] == "--comment" && strings.Trim(fields[i+1], "\"") == ingressOwner {
				fields[i+1] = ingressOwner
				fields[0] = "-D"
				if _, err := ingressCommand(fields...); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}
