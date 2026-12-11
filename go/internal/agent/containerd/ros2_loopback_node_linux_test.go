//go:build linux

package containerd

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// TestDeviceScopeROS2NodeBindsOnlyLoopback starts a real ROS 2 node with the
// environment the agent gives a device-scoped app and reads the node's UDP
// sockets. Unit tests cannot see why this matters (WDY-4495): from Iron on,
// CycloneDDS binds to a network address unless loopback is named, and on Humble
// naming it again makes CycloneDDS refuse the domain, so the node never starts.
// Both only show when a real RMW reads the environment. The distribution comes
// from the ROS_DISTRO that setup.bash exported, as it does in an app's image.
func TestDeviceScopeROS2NodeBindsOnlyLoopback(t *testing.T) {
	publisher := os.Getenv("WENDY_ROS2_INTEROP_PUBLISHER")
	if publisher == "" {
		t.Skip("needs a ROS 2 install; run .github/scripts/test-rtps-publisher-ros2.sh")
	}
	if !hasNonLoopbackIPv4(t) {
		t.Fatal("needs a network besides loopback: without one CycloneDDS has nothing else to choose")
	}

	domain := 87
	cfg := &appconfig.AppConfig{Frameworks: &appconfig.FrameworksConfig{
		ROS2: &appconfig.ROS2Config{Scope: "device", DomainID: &domain}}}
	env, err := buildROS2Env(cfg, "com.example.loopback", "", os.Environ())
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("python3", publisher, "--topic", "/wendy_interop/loopback", "--timeout", "60")
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waitOnce sync.Once
	wait := func() { waitOnce.Do(func() { _ = cmd.Wait() }) }
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		wait()
	})

	ready := make(chan bool, 1)
	go func() {
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			var message struct {
				Ready bool `json:"ready"`
			}
			if json.Unmarshal(lines.Bytes(), &message) == nil && message.Ready {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			wait()
			t.Fatalf("node exited before it was ready: %s", stderr.String())
		}
	case <-time.After(45 * time.Second):
		_ = cmd.Process.Kill()
		wait()
		t.Fatalf("node was not ready after 45s: %s", stderr.String())
	}

	addrs, err := udpLocalAddrs(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	loopback := false
	for _, addr := range addrs {
		switch {
		case addr.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}):
			loopback = true
		case addr.Addr().IsLoopback() || addr.Addr().IsUnspecified():
		default:
			t.Errorf("node bound %s: its DDS traffic depends on that address", addr)
		}
	}
	if !loopback {
		t.Errorf("node has no socket on 127.0.0.1; sockets: %v", addrs)
	}
}

// hasNonLoopbackIPv4 reports whether the machine has an IPv4 address that is
// neither loopback nor unspecified.
func hasNonLoopbackIPv4(t *testing.T) bool {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok {
			if ip := network.IP.To4(); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				return true
			}
		}
	}
	return false
}

// udpLocalAddrs returns the local address of every UDP socket pid holds.
// /proc/net/udp prints an IPv4 address as eight hex digits in host byte order,
// which on the little-endian machines these tests run on is reversed.
func udpLocalAddrs(pid int) ([]netip.AddrPort, error) {
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return nil, err
	}
	inodes := map[string]bool{}
	for _, entry := range entries {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()))
		if err == nil && strings.HasPrefix(target, "socket:[") {
			inodes[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
		}
	}
	table, err := os.ReadFile("/proc/net/udp")
	if err != nil {
		return nil, err
	}
	var out []netip.AddrPort
	for _, line := range strings.Split(string(table), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 || !inodes[fields[9]] {
			continue
		}
		host, port, _ := strings.Cut(fields[1], ":")
		raw, err := hex.DecodeString(host)
		if err != nil || len(raw) != 4 {
			continue
		}
		number, err := strconv.ParseUint(port, 16, 16)
		if err != nil {
			continue
		}
		out = append(out, netip.AddrPortFrom(netip.AddrFrom4([4]byte{raw[3], raw[2], raw[1], raw[0]}), uint16(number)))
	}
	return out, nil
}
