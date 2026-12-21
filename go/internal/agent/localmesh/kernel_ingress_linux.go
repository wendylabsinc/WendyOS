//go:build linux

package localmesh

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/hostnetwork"
)

const ingressOwner = "wendy-mesh-ingress"
const ingressChain = hostnetwork.MeshIngressChain

func ingressJump() []string {
	return []string{"-i", peerInterfacePrefix + "+", "-m", "comment", "--comment", hostnetwork.MeshInternetMarker, "-j", ingressChain}
}

// Insert the deny rule first, before the first peer TUN is created. Every
// exception is limited to the node's own /128. Sharing owns its shorter-lived
// lease control, DNS and encapsulation exceptions above this policy.
func ingressRules(address string, agentPort, registryPort uint16) [][]string {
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
	if registryPort != 0 {
		allow("-p", "tcp", "--dport", strconv.Itoa(int(registryPort)))
	}
	for i, r := range rules {
		rules[i] = append([]string{"-m", "comment", "--comment", ingressOwner}, r...)
	}
	return rules
}

func ingressCommand(args ...string) ([]byte, error) {
	return policyCommand(context.Background(), "ip6tables", append([]string{"-w", "3", "-t", "filter"}, args...)...)
}

func (k *Kernel) installIngress(port, registryPort uint16) error {
	if _, err := ingressCommand("-N", ingressChain); err != nil {
		return err
	}
	k.ingress = true
	for _, r := range ingressRules(k.device.MeshAddress().String(), port, registryPort) {
		if _, err := ingressCommand(append([]string{"-I", ingressChain, "1"}, r...)...); err != nil {
			return err
		}
	}
	_, err := ingressCommand(append([]string{"-I", "INPUT", "1"}, ingressJump()...)...)
	return err
}

// A rollback can leave the chain detached. Remove only our exact jump
// and tagged rules, including the original inline policy on older builds.
// Never flush a chain that might contain rules installed by someone else.
func reclaimIngress() error {
	out, err := ingressCommand("-S")
	if err != nil {
		return err
	}
	exists := false
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "-N "+ingressChain {
			exists = true
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "-A" || (fields[1] != "INPUT" && fields[1] != ingressChain) {
			continue
		}
		tagged := false
		for i := 2; i+1 < len(fields); i++ {
			if fields[i] == "--comment" {
				fields[i+1] = strings.Trim(fields[i+1], "\"")
				tagged = fields[i+1] == ingressOwner
			}
		}
		jump := fields[1] == "INPUT" && slices.Equal(fields[2:], ingressJump())

		inline := fields[1] == "INPUT" && strings.Contains(line, " -i "+peerInterfacePrefix+"+ ")
		if !jump && !(tagged && (fields[1] == ingressChain || inline)) {
			continue
		}
		fields[0] = "-D"
		if _, err := ingressCommand(fields...); err != nil {
			return err
		}
	}
	if exists {
		_, err = ingressCommand("-X", ingressChain)
	}
	return err
}
