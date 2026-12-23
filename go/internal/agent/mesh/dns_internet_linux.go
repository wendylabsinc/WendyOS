//go:build linux

package mesh

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

// StartInternetDNS listens only on loopback inside the entitled namespace. The
// shared gateway always refuses recursion, so siblings cannot borrow a grant
// by sending UDP with another service's source address. Redirect just the
// existing gateway resolver address, including for pre-upgrade resolv mounts.
func (s *DNSServer) StartInternetDNS(path, gateway string) (func(), error) {
	if net.ParseIP(gateway).To4() == nil {
		return nil, fmt.Errorf("invalid DNS gateway %q", gateway)
	}
	namespace, err := ns.GetNS(path)
	if err != nil {
		return nil, err
	}
	var pc net.PacketConn
	hook := []string{"-p", "udp", "-d", gateway, "--dport", "53", "-j", "WENDY-APP-DNS"}
	err = namespace.Do(func(host ns.NetNS) error {
		var hostInfo, targetInfo unix.Stat_t
		if err := unix.Fstat(int(host.Fd()), &hostInfo); err != nil {
			return err
		}
		if err := unix.Fstat(int(namespace.Fd()), &targetInfo); err != nil {
			return err
		}
		if hostInfo.Ino == targetInfo.Ino && hostInfo.Dev == targetInfo.Dev {
			return fmt.Errorf("internet DNS requires a private app network namespace")
		}
		cfg := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
			var bindErr error
			if err := raw.Control(func(fd uintptr) {
				bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, "lo")
			}); err != nil {
				return err
			}
			return bindErr
		}}
		var err error
		pc, err = cfg.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
		if err != nil {
			return err
		}
		// The namespace can survive an agent restart. Replace its old target
		// with this socket before installing (or reusing) the OUTPUT jump.
		const chain = "WENDY-APP-DNS"
		existing, err := dnsIPTables("-S", chain)
		if err != nil {
			if _, err = dnsIPTables("-N", chain); err != nil {
				return err
			}
		}
		target := []string{"-A", chain}
		if strings.Contains(existing, "-A "+chain+" ") {
			target = []string{"-R", chain, "1"}
		}
		port := strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port)
		if _, err = dnsIPTables(append(target, "-p", "udp", "-j", "REDIRECT", "--to-ports", port)...); err != nil {
			return err
		}
		if _, err = dnsIPTables(append([]string{"-C", "OUTPUT"}, hook...)...); err != nil {
			_, err = dnsIPTables(append([]string{"-I", "OUTPUT", "1"}, hook...)...)
		}
		return err
	})
	if err != nil {
		if pc != nil {
			_ = pc.Close()
		}
		_ = namespace.Close()
		return nil, err
	}
	started := make(chan struct{})
	ended := make(chan error, 1)
	srv := &dns.Server{
		PacketConn:        pc,
		NotifyStartedFunc: func() { close(started) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			s.handleQuery(w, r, gateway, true)
		}),
	}
	go func() { ended <- srv.ActivateAndServe() }()
	closeListener := func() {
		// Closing the socket withdraws the grant even when the namespace
		// has lost its veth. No IP or port is authorized on the host.
		err := namespace.Do(func(_ ns.NetNS) error {
			_, err := dnsIPTables(append([]string{"-D", "OUTPUT"}, hook...)...)
			return err
		})
		if err != nil {
			s.logger.Sugar().Warnf("remove app DNS redirect: %v", err)
		}
		_ = srv.Shutdown()
		_ = pc.Close()
		_ = namespace.Close()
	}
	select {
	case <-started:
		return closeListener, nil
	case err := <-ended:
		closeListener()
		return nil, fmt.Errorf("start namespace DNS: %w", err)
	}
}

func dnsIPTables(args ...string) (string, error) {
	out, err := exec.Command("iptables", append([]string{"-w", "5", "-t", "nat"}, args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("configure namespace DNS %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
