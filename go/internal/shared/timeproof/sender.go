// Package timeproof fetches, caches, and broadcasts signed time proofs for Wendy devices.
package timeproof

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/roughtime"
	"golang.org/x/net/ipv4"
)

const (
	multicastAddr = "239.255.87.84:5887"
	multicastTTL  = 1
)

// roughtimeQueryFn is indirected for tests.
var roughtimeQueryFn = roughtime.Query

// Process-lifetime cache (no TTL): the CLI is one-shot, so one proof per run.
var (
	proofMu     sync.Mutex
	proofPkt    []byte
	proofResult roughtime.Result
	proofCached bool
	// proofFromDisk records that the proof in use came from the on-disk cache
	// rather than a live query, and proofAge how old it was when read, so callers
	// can report both.
	proofFromDisk bool
	proofAge      time.Duration
)

// ProofFromCache reports whether the proof this run broadcast came from the
// on-disk cache instead of a live Roughtime query, and how old it was when read.
func ProofFromCache() (bool, time.Duration) {
	proofMu.Lock()
	defer proofMu.Unlock()
	return proofFromDisk, proofAge
}

// resetProofCache clears the per-process proof cache (test helper).
func resetProofCache() {
	proofMu.Lock()
	defer proofMu.Unlock()
	proofPkt, proofResult, proofCached, proofFromDisk, proofAge = nil, roughtime.Result{}, false, false, 0
}

// FetchProofPacket queries a Roughtime server and returns the encoded
// WendyDatagram packet plus the raw result. The result is memoized for the
// life of the process so fixing several devices in one CLI run issues at most
// one Roughtime query.
func FetchProofPacket(ctx context.Context) ([]byte, roughtime.Result, error) {
	proofMu.Lock()
	defer proofMu.Unlock()
	if proofCached {
		return proofPkt, proofResult, nil
	}
	result, err := roughtimeQueryFn(ctx, roughtime.Servers)
	if err != nil {
		// No route to a Roughtime server. Fall back to the proof kept from a run
		// that did have one: it is signed by the same servers, and the agent only
		// ever advances its clock, so an out-of-date proof cannot make things
		// worse than having none.
		//
		// Not when the caller abandoned the operation: relaying a time nobody asked
		// for any more is not a rescue. A deadline expiring is the opposite case —
		// servers that do not answer consume the whole budget, so this is how "no
		// route" usually presents, and refusing the cache here would disable the
		// fallback exactly where it is needed.
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, roughtime.Result{}, fmt.Errorf("roughtime query: %w", err)
		}
		cached, fetchedAt, cacheErr := loadProof()
		if cacheErr != nil {
			return nil, roughtime.Result{}, fmt.Errorf("roughtime query: %w", err)
		}
		pkt, encErr := encodeProofPacket(cached)
		if encErr != nil {
			return nil, roughtime.Result{}, fmt.Errorf("roughtime query: %w (cached proof unusable: %v)", err, encErr)
		}
		proofPkt, proofResult, proofCached = pkt, cached, true
		proofFromDisk, proofAge = true, time.Since(fetchedAt)
		return proofPkt, proofResult, nil
	}
	pkt, err := encodeProofPacket(result)
	if err != nil {
		return nil, roughtime.Result{}, err
	}
	proofPkt, proofResult, proofCached = pkt, result, true
	// Best-effort: keep it for a future run that cannot reach a server.
	_ = storeProof(result, time.Now())
	return proofPkt, proofResult, nil
}

// cacheProofTimeout bounds the post-login proof fetch. Nothing waits on the
// result, so a host that cannot reach a Roughtime server must not hold up the
// command that triggered it.
const cacheProofTimeout = 5 * time.Second

// CacheProof fetches a proof and stores it for later offline use, discarding any
// error. Called where the host is known to have working cloud access — notably
// straight after issuing a certificate, which pairs the proof with that cert: it
// asserts a time at or after the cert's NotBefore, which is the advance a device
// behind that cert needs.
func CacheProof(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, cacheProofTimeout)
	defer cancel()
	_, _, _ = FetchProofPacket(ctx)
}

// encodeProofPacket builds the WendyDatagram packet the agent verifies. The wire
// format names the server by its index in roughtime.Servers, so a result naming a
// server this build does not know cannot be encoded — silently sending index 0
// would have the device verify against the wrong key.
func encodeProofPacket(result roughtime.Result) ([]byte, error) {
	serverIdx := -1
	for i, s := range roughtime.Servers {
		if s.Name == result.Server {
			serverIdx = i
			break
		}
	}
	if serverIdx < 0 {
		return nil, fmt.Errorf("unknown roughtime server %q", result.Server)
	}
	payload := roughtime.EncodeRoughtimePayload(roughtime.RoughtimePayload{
		ServerIndex: uint8(serverIdx), //nolint:gosec — bounded by len(roughtime.Servers)
		Nonce:       result.Nonce,
		Response:    result.RawResponse,
	})
	return roughtime.Encode(roughtime.Datagram{
		MsgType: roughtime.MsgTypeRoughtime,
		Payload: payload,
	}), nil
}

// BroadcastTime fetches a Roughtime proof and multicasts it as a WendyDatagram
// on all active multicast-capable network interfaces. Individual interface
// errors are skipped, but an error is returned when no interface accepts the
// packet so callers never report a broadcast that did not happen.
func BroadcastTime(ctx context.Context) (roughtime.Result, error) {
	pkt, result, err := FetchProofPacket(ctx)
	if err != nil {
		return roughtime.Result{}, err
	}
	if err := sendMulticast(pkt); err != nil {
		return roughtime.Result{}, err
	}
	return result, nil
}

type multicastPacketConn interface {
	SetMulticastInterface(*net.Interface) error
	SetMulticastTTL(int) error
	WriteTo([]byte, *ipv4.ControlMessage, net.Addr) (int, error)
	Close() error
}

var (
	listMulticastInterfaces = net.Interfaces
	listInterfaceAddrs      = func(iface *net.Interface) ([]net.Addr, error) { return iface.Addrs() }
	// newMulticastPacketConn binds to local, or to the wildcard when local is nil.
	newMulticastPacketConn = func(local net.IP) (multicastPacketConn, error) {
		addr := "0.0.0.0:0"
		if local != nil {
			addr = net.JoinHostPort(local.String(), "0")
		}
		conn, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return nil, err
		}
		return ipv4.NewPacketConn(conn), nil
	}
)

// interfaceIPv4 lists iface's IPv4 addresses. The proof is sent from each:
// a device that routes only over this link drops packets from other sources.
func interfaceIPv4(iface *net.Interface) []net.IP {
	addrs, err := listInterfaceAddrs(iface)
	if err != nil {
		return nil
	}
	var ips []net.IP
	for _, addr := range addrs {
		if ipn, ok := addr.(*net.IPNet); ok && ipn.IP.To4() != nil {
			ips = append(ips, ipn.IP.To4())
		}
	}
	return ips
}

func sendMulticast(pkt []byte) error {
	dst, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		return fmt.Errorf("resolving multicast destination: %w", err)
	}
	ifaces, err := listMulticastInterfaces()
	if err != nil {
		return fmt.Errorf("listing network interfaces: %w", err)
	}

	sent := 0
	var failures []error
	send := func(iface *net.Interface, source net.IP) bool {
		if err := sendFrom(pkt, iface, source, dst); err != nil {
			failures = append(failures, err)
			return false
		}
		sent++
		return true
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagLoopback != 0 ||
			iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		sentHere := false
		for _, source := range interfaceIPv4(&iface) {
			sentHere = send(&iface, source) || sentHere
		}
		// No IPv4 address, or none could be bound: send unbound.
		if !sentHere {
			send(&iface, nil)
		}
	}

	if sent > 0 {
		return nil
	}
	if len(failures) > 0 {
		return fmt.Errorf("broadcasting time proof: %w", errors.Join(failures...))
	}
	return errors.New("broadcasting time proof: no active multicast-capable network interfaces")
}

// sendFrom sends pkt out of iface from source, or unbound when source is nil.
func sendFrom(pkt []byte, iface *net.Interface, source net.IP, dst net.Addr) error {
	name := iface.Name
	if source != nil {
		name += " (" + source.String() + ")"
	}
	conn, err := newMulticastPacketConn(source)
	if err != nil {
		return fmt.Errorf("%s: opening UDP socket: %w", name, err)
	}
	defer func() { _ = conn.Close() }()

	// Without this, every copy follows the default multicast route and leaves
	// through the same interface (for example Wi-Fi), not the device's link.
	if err := conn.SetMulticastInterface(iface); err != nil {
		return fmt.Errorf("%s: selecting multicast interface: %w", name, err)
	}
	if err := conn.SetMulticastTTL(multicastTTL); err != nil {
		return fmt.Errorf("%s: setting multicast TTL: %w", name, err)
	}
	if _, err := conn.WriteTo(pkt, nil, dst); err != nil {
		return fmt.Errorf("%s: sending multicast packet: %w", name, err)
	}
	return nil
}
