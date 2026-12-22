// Package pintarget maps caller-selected device addresses to saved identity
// keys. Discovery aliases are removal hints only and cannot grant trust.
package pintarget

import (
	"net"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

const vmForwardHost = "127.0.0.1"
const vmDeviceIDPrefix = "vm:"
const agentMTLSPortOffset = 1

func Statuses() ([]vm.Status, error) {
	store, err := vm.NewStore()
	if err != nil {
		return nil, err
	}
	return store.Statuses()
}

func PinKeyForAddr(addr string) string {
	return PinKey(addr, func(port int) (string, bool) { return RunningVM(port, Statuses) })
}
func VMForwardDialAddr(addr string) string {
	return ForwardDial(addr, func(port int) (string, bool) { return RunningVM(port, Statuses) }, func(name string, addr string) string {
		return AgentForward(name, addr, func(name string) (int, bool) { return RunningPort(name, Statuses) })
	})
}
func CachedDeviceHostEntry(host string) (discoverycache.Entry, bool) {
	return CachedHost(host, discoverycache.Load)
}
func PinCandidateKeys(pinKey string) []string { return Candidates(pinKey, CachedDeviceHostEntry) }

func SimulatorName(device string) (string, bool, error) {
	name := ""
	switch {
	case device == "sim" || device == "simulator":
		name = "sim"
	case strings.HasPrefix(device, vmDeviceIDPrefix):
		name = strings.TrimPrefix(device, vmDeviceIDPrefix)
	default:
		return "", false, nil
	}
	if err := vm.ValidName(name); err != nil {

		return "", false, err
	}
	return name, true, nil
}

func PinKey(addr string, loopbackVMNameFn func(int) (string, bool)) string {
	// SplitHostPort accepts non-numeric service names, so vm:dev would
	// otherwise become just "vm" when unpin derives its key.
	if name, matched, err := SimulatorName(addr); err == nil && matched {
		return vmDeviceIDPrefix + name
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimSpace(addr)
	}
	// Compared as typed: only the literal address reaches the forward.
	if host == vmForwardHost {
		if p, convErr := strconv.Atoi(port); convErr == nil {
			if name, ok := loopbackVMNameFn(p); ok {
				return vmDeviceIDPrefix + name
			}
		}
	}
	return host
}

func RunningVM(port int, vmStatusesFn func() ([]vm.Status, error)) (string, bool) {
	statuses, err := vmStatusesFn()
	if err != nil {
		return "", false
	}
	match := ""
	for _, st := range statuses {
		if vm.IsLiteProfile(st.Meta.Profile) {
			continue
		}
		if !st.Running || st.State.NetMode != vm.NetUser || st.State.AgentPort == 0 {
			continue
		}
		if port != st.State.AgentPort {
			continue
		}
		if match != "" {
			return "", false
		}
		match = st.Name
	}
	return match, match != ""
}

func RunningPort(name string, vmStatusesFn func() ([]vm.Status, error)) (int, bool) {
	statuses, err := vmStatusesFn()
	if err != nil {
		return 0, false
	}
	for _, st := range statuses {
		if vm.IsLiteProfile(st.Meta.Profile) {
			continue
		}
		if st.Name == name && st.Running && st.State.NetMode == vm.NetUser && st.State.AgentPort != 0 {
			return st.State.AgentPort, true
		}
	}
	return 0, false
}

func AgentForward(name, addr string, runningVMAgentPortFn func(string) (int, bool)) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != vmForwardHost {
		return addr
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return addr
	}
	agentPort, ok := runningVMAgentPortFn(name)
	if !ok || p != agentPort+agentMTLSPortOffset {
		return addr
	}
	return net.JoinHostPort(vmForwardHost, strconv.Itoa(agentPort))
}

func ForwardDial(addr string, loopbackVMNameFn func(int) (string, bool), vmAgentForwardAddr func(string, string) string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != vmForwardHost {
		return addr
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= agentMTLSPortOffset {
		return addr
	}
	// A VM's own agent port keys as that VM already.
	if _, ok := loopbackVMNameFn(p); ok {
		return addr
	}
	name, ok := loopbackVMNameFn(p - agentMTLSPortOffset)
	if !ok {
		return addr
	}
	return vmAgentForwardAddr(name, addr)
}

func Candidates(pinKey string, cachedDeviceHostEntry func(string) (discoverycache.Entry, bool)) []string {
	if pinKey == "" {
		return nil
	}
	candidates := []string{pinKey}
	// Best effort by construction: cachedDeviceHostEntry reports false for an
	// unopenable cache, an unreadable one, and a plain miss alike, and every
	// one of those degrades to exactly the single-key list above.
	entry, ok := cachedDeviceHostEntry(pinKey)
	if !ok {
		return candidates
	}
	seen := map[string]bool{NormalizeMDNSHost(pinKey): true}
	for _, alias := range []string{entry.MeshName, entry.DisplayName} {
		norm := NormalizeMDNSHost(alias)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		candidates = append(candidates, alias)
	}
	return candidates
}

func LookupPin(cfg *config.Config, pinKey string) (config.DevicePin, string, bool) {
	if cfg == nil || pinKey == "" {
		return config.DevicePin{}, "", false
	}
	pin, ok := cfg.DevicePinFor(pinKey)
	if !ok {
		return config.DevicePin{}, "", false
	}
	return pin, pinKey, true
}

func CachedEntry(cache *discoverycache.Cache, host string) (discoverycache.Entry, bool) {
	want := NormalizeMDNSHost(host)
	var best discoverycache.Entry
	var found bool
	for _, e := range cache.Entries() {
		if NormalizeMDNSHost(e.Hostname) != want {
			continue
		}
		if !found || e.LastSeen.After(best.LastSeen) {
			best, found = e, true
		}
	}
	return best, found
}

func CachedHost(host string, deviceCacheLoadFn func() (*discoverycache.Cache, error)) (discoverycache.Entry, bool) {
	cache, err := deviceCacheLoadFn()
	if err != nil || cache == nil {
		return discoverycache.Entry{}, false
	}
	return CachedEntry(cache, host)
}

func NormalizeMDNSHost(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return strings.TrimSuffix(h, ".local")
}

func OpenPinStore() certs.PinChecker {
	dir, err := config.ConfigDir()
	if err != nil {
		return nil
	}
	store, err := devicepin.Open(dir)
	if err != nil {
		return nil
	}
	return store
}

func OpenLocalPinStore() (*devicepin.Store, error) {
	dir, err := config.ConfigDir()
	if err != nil {
		return nil, err
	}
	return devicepin.OpenForLocalKeys(dir)
}
