package commands

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// withUSBDirectStubs stubs candidate enumeration and the version probe. The
// pre-dial liveness gate is stubbed to succeed, so tests exercise the behaviour
// that follows it; stubUSBDirectPreDial overrides that where the gate itself is
// under test.
func withUSBDirectStubs(t *testing.T, cands []discovery.USBDirectCandidate,
	probe func(ctx context.Context, address string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error)) {
	t.Helper()
	origCands, origProbe := usbDirectCandidatesFn, getAgentVersionAtAddress
	usbDirectCandidatesFn = func() []discovery.USBDirectCandidate { return cands }
	getAgentVersionAtAddress = probe
	t.Cleanup(func() { usbDirectCandidatesFn, getAgentVersionAtAddress = origCands, origProbe })
	stubUSBDirectPreDial(t, func(context.Context, discovery.USBDirectCandidate) bool { return true })
}

func stubUSBDirectPreDial(t *testing.T, gate func(context.Context, discovery.USBDirectCandidate) bool) {
	t.Helper()
	orig := usbDirectPreDialFn
	usbDirectPreDialFn = gate
	t.Cleanup(func() { usbDirectPreDialFn = orig })
}

func TestProbeUSBDirectDevicesBuildsLANDevice(t *testing.T) {
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enx001122334455", Zone: "enx001122334455"}},
		func(_ context.Context, address string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			want := "[fe80::5741:1%enx001122334455]:50051"
			if address != want {
				t.Errorf("probe address = %q, want %q", address, want)
			}
			return true, &agentpb.GetAgentVersionResponse{Hostname: "wendy-orin", Version: "1.2.3", Os: "linux"}, certs.WendyIdentity{}, nil
		})

	devs := probeUSBDirectDevices(context.Background())
	if len(devs) != 1 {
		t.Fatalf("got %d devices, want 1", len(devs))
	}
	d := devs[0]
	// Port is the ADVERTISED mTLS port (50052), matching what an mDNS-resolved
	// provisioned device carries — see TestProbedUSBDeviceDialsPlaintextPort.
	if d.Hostname != "wendy-orin.local" || d.DisplayName != "wendy-orin" ||
		d.IPAddress != "fe80::5741:1%enx001122334455" || d.Port != 50052 ||
		!d.IsMTLS || d.USB == "" || d.NetworkInterface != "enx001122334455" ||
		!d.IsWendyDevice || d.AgentVersion != "1.2.3" || d.InterfaceType != string(models.InterfaceLAN) {
		t.Fatalf("unexpected device: %+v", d)
	}
}

// A cabled board's row carries the identity its handshake proved, so its mesh
// sighting joins the row instead of being listed again.
func TestProbeUSBDirectDevicesCarriesVerifiedIdentity(t *testing.T) {
	const principal = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/dece046b-8dd5-40a8-924f-eb33f6cec6fb"
	for _, tc := range []struct {
		name          string
		proved        certs.WendyIdentity
		principal, tn string
	}{
		{name: "verified", proved: certs.WendyIdentity{Principal: principal, TenantUUID: "5c9e14bb-49c0-4178-9cc5-493a151f9885"}, principal: principal, tn: "5c9e14bb-49c0-4178-9cc5-493a151f9885"},
		{name: "unverified", proved: certs.WendyIdentity{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withUSBDirectStubs(t,
				[]discovery.USBDirectCandidate{{Interface: "enxc2ce19ca4d37", Zone: "enxc2ce19ca4d37"}},
				func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
					return true, &agentpb.GetAgentVersionResponse{Hostname: "dragonwing-iq8-bk", Version: "1.2.3"}, tc.proved, nil
				})

			devs := probeUSBDirectDevices(context.Background())
			if len(devs) != 1 {
				t.Fatalf("got %d devices, want 1", len(devs))
			}
			if devs[0].PrincipalURI != tc.principal || devs[0].TenantUUID != tc.tn {
				t.Fatalf("identity = %q/%q, want %q/%q", devs[0].PrincipalURI, devs[0].TenantUUID, tc.principal, tc.tn)
			}
		})
	}
}

// The picker and `wendy discover` render a probe-built device's version strings
// as they are, so they are sanitised like the ones a LAN probe returns.
func TestProbeUSBDirectDevicesSanitisesProbeStrings(t *testing.T) {
	osVersion := "0.20.1\u009b0m"
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enx001122334455", Zone: "enx001122334455"}},
		func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			return false, &agentpb.GetAgentVersionResponse{Hostname: "wendy-orin", Version: "\x1b[31m1.2.3‮", Os: "linux\x07", OsVersion: &osVersion}, certs.WendyIdentity{}, nil
		})

	devs := probeUSBDirectDevices(context.Background())
	if len(devs) != 1 {
		t.Fatalf("got %d devices, want 1", len(devs))
	}
	d := devs[0]
	if d.AgentVersion != "1.2.3" || d.OS != "linux" || d.OSVersion != "0.20.10m" {
		t.Fatalf("AgentVersion/OS/OSVersion = %q/%q/%q, want 1.2.3/linux/0.20.10m", d.AgentVersion, d.OS, d.OSVersion)
	}
}

// A probe-built device is fed straight into the picker and the connect path, so
// its Port must survive the mTLS→plaintext offset math in lanAgentAddresses and
// land back on the port the probe actually reached the agent on.
func TestProbedUSBDeviceDialsPlaintextPort(t *testing.T) {
	for _, isMTLS := range []bool{true, false} {
		withUSBDirectStubs(t,
			[]discovery.USBDirectCandidate{{Interface: "enxa", Zone: "enxa"}},
			func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
				return isMTLS, &agentpb.GetAgentVersionResponse{Hostname: "wendy-orin"}, certs.WendyIdentity{}, nil
			})

		devs := probeUSBDirectDevices(context.Background())
		if len(devs) != 1 {
			t.Fatalf("isMTLS=%v: got %d devices, want 1", isMTLS, len(devs))
		}
		got := lanAgentAddresses(devs[0])
		if len(got) != 2 {
			t.Fatalf("isMTLS=%v: lanAgentAddresses() = %v, want the link-local and .local addresses", isMTLS, got)
		}
		for _, addr := range got {
			if !strings.HasSuffix(addr, ":50051") {
				t.Fatalf("isMTLS=%v: address %q must dial the plaintext port 50051", isMTLS, addr)
			}
		}
	}
}

func TestProbeUSBDirectDevicesSkipsNonAnswering(t *testing.T) {
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enxdead", Zone: "enxdead"}},
		func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			return false, nil, certs.WendyIdentity{}, context.DeadlineExceeded
		})
	if devs := probeUSBDirectDevices(context.Background()); len(devs) != 0 {
		t.Fatalf("got %d devices, want 0", len(devs))
	}
}

func TestProbeUSBDirectDevicesNoCandidatesDialsNothing(t *testing.T) {
	withUSBDirectStubs(t, nil,
		func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			t.Fatal("probe must not be called with no candidates")
			return false, nil, certs.WendyIdentity{}, nil
		})
	if devs := probeUSBDirectDevices(context.Background()); devs != nil {
		t.Fatalf("got %v, want nil", devs)
	}
}

// A USB ethernet dongle with nothing behind it is indistinguishable from a
// device at enumeration time, so the expensive mTLS-per-cert path must not run
// until a raw TCP connect proves something is listening.
func TestProbeUSBDirectDevicesSkipsCandidateFailingPreDial(t *testing.T) {
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enxdongle", Zone: "enxdongle"}},
		func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			t.Fatal("version probe must not run for a candidate that failed the pre-dial gate")
			return false, nil, certs.WendyIdentity{}, nil
		})
	stubUSBDirectPreDial(t, func(context.Context, discovery.USBDirectCandidate) bool { return false })

	if devs := probeUSBDirectDevices(context.Background()); len(devs) != 0 {
		t.Fatalf("got %d devices, want 0", len(devs))
	}
}

func TestUSBDirectFallbackSkipsCandidateFailingPreDial(t *testing.T) {
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enxdongle", Zone: "enxdongle"}},
		getAgentVersionAtAddress)
	stubUSBDirectPreDial(t, func(context.Context, discovery.USBDirectCandidate) bool { return false })

	origConnect := usbDirectConnectFn
	usbDirectConnectFn = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Fatal("connect must not run for a candidate that failed the pre-dial gate")
		return nil, nil
	}
	t.Cleanup(func() { usbDirectConnectFn = origConnect })

	if _, ok := usbDirectFallback(context.Background(), "wendy-orin.local"); ok {
		t.Fatal("a candidate with nothing listening must not yield a fallback connection")
	}
}

// The gate must accept either agent port: an unprovisioned agent serves
// plaintext on 50051, while a provisioned one shuts that listener down and
// serves only mTLS on 50052, so gating on 50051 alone would hide every
// provisioned device.
func TestAnyAgentPortAnswers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go closeAcceptedConnections(listener)
	t.Cleanup(func() { listener.Close() })
	live := listener.Addr().String()
	dead := closedTCPAddr(t)

	tests := []struct {
		name      string
		answering int // agent port whose address points at the live listener
		want      bool
	}{
		{name: "unprovisioned agent answers on the plaintext port", answering: agentdial.DefaultPort, want: true},
		{name: "provisioned agent answers only on the mTLS port", answering: agentdial.DefaultPort + agentdial.MTLSPortOffset, want: true},
		{name: "dead usb dongle answers on neither", answering: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := anyAgentPortAnswers(context.Background(), func(port int) string {
				if port == tt.answering {
					return live
				}
				return dead
			})
			if got != tt.want {
				t.Fatalf("anyAgentPortAnswers() = %v, want %v", got, tt.want)
			}
		})
	}
}

// closedTCPAddr returns a loopback address nothing listens on, so a connect
// there is refused immediately rather than waiting out the dial timeout.
func closedTCPAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()
	return addr
}

func TestMergeUSBDirectDevices(t *testing.T) {
	existing := []models.LANDevice{
		{Hostname: "wendy-orin.local", IPAddress: "192.168.1.50", Port: 50051, ID: "abc123"},
		{Hostname: "wendy-pi.local", IPAddress: "192.168.1.60", Port: 50051},
	}
	probed := []models.LANDevice{
		// Matches wendy-orin by hostname → enriches, does not duplicate.
		{Hostname: "wendy-orin.local", DisplayName: "wendy-orin", IPAddress: "fe80::5741:1%enxa", NetworkInterface: "enxa", USB: "enxa", Port: 50051},
		// No mDNS counterpart → appended.
		{Hostname: "wendy-thor.local", DisplayName: "wendy-thor", IPAddress: "fe80::5741:1%enxb", NetworkInterface: "enxb", USB: "enxb", Port: 50051},
	}

	got := mergeUSBDirectDevices(existing, probed)
	if len(got) != 3 {
		t.Fatalf("got %d devices, want 3: %+v", len(got), got)
	}
	orin := got[0]
	if orin.ID != "abc123" || orin.USB != "enxa" || orin.NetworkInterface != "enxa" {
		t.Fatalf("orin not enriched: %+v", orin)
	}
	if orin.IPAddress != "192.168.1.50" {
		t.Fatalf("mDNS-discovered address must be preserved, got %q", orin.IPAddress)
	}
	if got[2].Hostname != "wendy-thor.local" {
		t.Fatalf("probed-only device not appended: %+v", got[2])
	}
}

func TestShouldProbeUSBDirect(t *testing.T) {
	cases := []struct {
		types []models.InterfaceType
		want  bool
	}{
		{nil, true}, // "all types"
		{[]models.InterfaceType{models.InterfaceLAN}, true},
		{[]models.InterfaceType{models.InterfaceBluetooth}, false},
	}
	for _, c := range cases {
		if got := shouldProbeUSBDirect(discovery.DiscoveryOptions{Types: c.types}); got != c.want {
			t.Fatalf("shouldProbeUSBDirect(%v) = %v, want %v", c.types, got, c.want)
		}
	}
}

func TestResolveAddrOnceSkipsResolutionForZonedIPLiteral(t *testing.T) {
	origLookup := cliDial.LookupHost
	cliDial.LookupHost = func(context.Context, string) ([]string, error) {
		t.Fatal("resolver must not run for a zoned IPv6 literal")
		return nil, nil
	}
	t.Cleanup(func() { cliDial.LookupHost = origLookup })

	addr := "[fe80::5741:1%enx0]:50051"
	if got := cliDial.ResolveAddrOnce(context.Background(), addr); got != addr {
		t.Fatalf("resolveAddrOnce = %q, want unchanged %q", got, addr)
	}
}

// fakeVersionClient overrides only GetAgentVersion; every other method of the
// embedded (nil) interface panics if called, which is what we want in tests.
type fakeVersionClient struct {
	agentpb.WendyAgentServiceClient
	resp *agentpb.GetAgentVersionResponse
	err  error
}

func (f fakeVersionClient) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest, ...grpc.CallOption) (*agentpb.GetAgentVersionResponse, error) {
	return f.resp, f.err
}

// recordingCloser observes whether Close was called on it. Attaching one via
// AgentConnection.ExtraClosers makes AgentConnection.Close() observable in
// tests: with a nil Conn and no ExtraClosers, Close() silently no-ops, so a
// bare fake connection can't prove a mismatched/errored fallback candidate
// was actually closed.
type recordingCloser struct{ closed bool }

func (r *recordingCloser) Close() error { r.closed = true; return nil }

func TestUSBDirectFallbackMatchesHostname(t *testing.T) {
	withUSBDirectStubs(t,
		[]discovery.USBDirectCandidate{{Interface: "enxa", Zone: "enxa"}},
		getAgentVersionAtAddress) // unused by fallback; keep original semantics

	rec := &recordingCloser{}
	origConnect := usbDirectConnectFn
	usbDirectConnectFn = func(_ context.Context, addr string) (*grpcclient.AgentConnection, error) {
		if addr != "[fe80::5741:1%enxa]:50051" {
			t.Errorf("dial addr = %q", addr)
		}
		return &grpcclient.AgentConnection{
			AgentService: fakeVersionClient{resp: &agentpb.GetAgentVersionResponse{Hostname: "wendy-orin"}},
			ExtraClosers: []io.Closer{rec},
		}, nil
	}
	t.Cleanup(func() { usbDirectConnectFn = origConnect })

	conn, ok := usbDirectFallback(context.Background(), "wendy-orin.local")
	if !ok || conn == nil {
		t.Fatal("expected a matched connection")
	}
	if rec.closed {
		t.Fatal("a matched connection must be returned live, not closed")
	}
	if cached, ok := conn.CachedAgentVersion(); !ok || cached.GetHostname() != "wendy-orin" {
		t.Fatalf("matched connection did not retain its successful version probe: (%v, %v)", cached, ok)
	}
}

func TestUSBDirectFallbackRejectsWrongOrUnknownHostname(t *testing.T) {
	for name, resp := range map[string]*agentpb.GetAgentVersionResponse{
		"wrong device": {Hostname: "wendy-pi"},
		"old agent":    {Hostname: ""},
	} {
		t.Run(name, func(t *testing.T) {
			withUSBDirectStubs(t,
				[]discovery.USBDirectCandidate{{Interface: "enxa", Zone: "enxa"}},
				getAgentVersionAtAddress)
			rec := &recordingCloser{}
			origConnect := usbDirectConnectFn
			usbDirectConnectFn = func(context.Context, string) (*grpcclient.AgentConnection, error) {
				return &grpcclient.AgentConnection{AgentService: fakeVersionClient{resp: resp}, ExtraClosers: []io.Closer{rec}}, nil
			}
			t.Cleanup(func() { usbDirectConnectFn = origConnect })

			if _, ok := usbDirectFallback(context.Background(), "wendy-orin.local"); ok {
				t.Fatal("must not connect to a device with a different or unknown hostname")
			}
			if !rec.closed {
				t.Fatal("rejected connection must be closed")
			}
		})
	}
}

func TestUSBDirectFallbackNoCandidates(t *testing.T) {
	withUSBDirectStubs(t, nil, getAgentVersionAtAddress)
	if _, ok := usbDirectFallback(context.Background(), "wendy-orin.local"); ok {
		t.Fatal("no candidates must mean no fallback")
	}
}
