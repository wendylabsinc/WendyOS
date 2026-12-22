package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"google.golang.org/grpc"
)

// TestLanDialCandidatesIncludesEverySightedAddress proves the picker connect
// path supplies the dial ladder with every interface a multi-homed device was
// seen at (models.LANDevice.Addresses), not just the primary — the discovery
// half of the fix. The ladder end is proven by TestLadderWalksEveryCandidateAddress.
func TestLanDialCandidatesIncludesEverySightedAddress(t *testing.T) {
	dev := models.LANDevice{
		DisplayName: "orin",
		Hostname:    "orin.local",
		IPAddress:   "192.168.1.69",
		// A WiFi IPv4 (primary) plus a USB link-local IPv4 the CLI may be the
		// only path actually reachable.
		Addresses: []string{"192.168.1.69", "169.254.1.2"},
		Port:      50051,
	}

	cands := lanDialCandidates(context.Background(), dev)

	wantAddrs := []string{"192.168.1.69", "169.254.1.2"}
	for _, want := range wantAddrs {
		found := false
		for _, c := range cands {
			host, _, err := net.SplitHostPort(c)
			if err == nil && host == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("address %s was dropped from the dial candidates %v", want, cands)
		}
	}
	// A single-address device must still work (fall back to the primary path).
	single := lanDialCandidates(context.Background(), models.LANDevice{Hostname: "n.local", IPAddress: "10.0.0.5", Port: 50051})
	if len(single) == 0 {
		t.Fatal("single-address device produced no dial candidates")
	}
}

// TestPinnedUnreachableDoesNotBlameThePin is the bug report, in test form.
//
// A pinned device on a rotating-DHCP network moves to a new address. Every mTLS
// rung against the address we happen to hold fails with a plain transport error
// — nothing answered, no certificate was ever seen, no identity was ever
// compared. The pin is intact and the device is fine; only the routing is
// stale.
//
// The message the user got in that situation told them their device's identity
// was suspect and invited them to run `wendy device unpin`, which destroys a
// valid trust binding to work around a reachability problem. "No authenticated
// endpoint answered" and "the wrong device answered" are different facts and
// must not share a message.
func TestPinnedUnreachableDoesNotBlameThePin(t *testing.T) {
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		"orin": {OrgID: 7, CloudGRPC: "grpc.wendy.dev:443", AssetID: "42", Source: config.PinSourceLAN},
	}})
	setPinCache(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	target := cliDial.NewTarget("orin.local", deadAgentAddr(t))
	conn, _, err := cliDial.WithCerts(ctx, target, []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Fatal("ladder returned no error for a pinned host whose mTLS rungs all failed")
	}

	msg := err.Error()
	if strings.Contains(msg, "device unpin") {
		t.Errorf("nothing answered, so no identity was ever compared, yet the error tells the user to unpin:\n  %s", msg)
	}
	if !strings.Contains(msg, "pin is intact") {
		t.Errorf("error must say the pin is intact so the user does not reach for unpin anyway:\n  %s", msg)
	}
	if !strings.Contains(msg, "reachability") {
		t.Errorf("error must name reachability as the likely cause:\n  %s", msg)
	}

	// Typed, so the two facts are distinguishable without matching wording.
	if !errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint) {
		t.Errorf("err = %v does not read as errNoAuthenticatedEndpoint", err)
	}
	if errors.Is(err, agentdial.ErrDeviceIdentityRefused) {
		t.Errorf("err = %v reads as an identity refusal, but no identity was ever compared", err)
	}
	// ...but it must still forbid the unauthenticated Bluetooth fallback: this
	// host is PINNED, so we know it authenticates, and a BLE peer advertising
	// its name proves nothing (see blocksUnauthenticatedFallback).
	if !agentdial.BlocksUnauthenticatedFallback(err) {
		t.Errorf("err = %v would let a pinned device be reached over a transport that enforces nothing", err)
	}
}

// A saved device and no stored login at all (WDY-4295): the ladder has no
// certificate to present, so it attempts nothing. It used to report that as "a
// reachability problem" and send the user to check the agent and DNS, with no
// sign-in step. Nothing is known about the device's reachability; the missing
// login is the one fact there is.
func TestPinnedDeviceWithoutALoginIsToldToSignIn(t *testing.T) {
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		"orin": {OrgID: 7, CloudGRPC: "grpc.wendy.dev:443", AssetID: "42", Source: config.PinSourceLAN},
	}})
	setPinCache(t)
	origPlaintext := cliDial.ConnectPlaintext
	cliDial.ConnectPlaintext = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Error("a pinned host was dialled in plaintext")
		return nil, errors.New("plaintext forbidden")
	}
	t.Cleanup(func() { cliDial.ConnectPlaintext = origPlaintext })

	addr := deadAgentAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := cliDial.WithCerts(ctx, cliDial.NewTarget("orin.local", addr), nil)
	if conn != nil {
		conn.Close()
		t.Fatal("a pinned device was connected to without a certificate")
	}

	const step = "Run 'wendy auth login' with an account that can access the device's organization, then retry."
	want := "Not signed in: this CLI has no client certificates, so it could not attempt an authenticated connection to device \"orin.local\".\n" +
		"The saved pin is intact; unpinning the device is not the fix.\n  " + step
	if err == nil || err.Error() != want {
		t.Fatalf("message:\n%v\nwant:\n%s", err, want)
	}
	// The step is listed once, and JSON mode reports it apart from the message.
	if steps := NextSteps(err); !reflect.DeepEqual(steps, []string{step}) {
		t.Errorf("next steps = %q, want the sign-in step alone", steps)
	}
	if got := messageWithoutNextSteps(err); strings.Contains(got, "wendy auth login") || !strings.HasSuffix(got, "is not the fix.") {
		t.Errorf("message without its steps = %q", got)
	}
	if got := ErrorClass(err); got != "auth_required" {
		t.Errorf("ErrorClass = %q, want auth_required: no login is stored, and nothing was dialled", got)
	}
	if got := ExecutionErrorClass(newDeviceDialError(addr, err)); got != "auth_required" {
		t.Errorf("ExecutionErrorClass of the dial error = %q, want auth_required", got)
	}

	// Still the pinned refusal to every caller that branches on it.
	if !errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint) || errors.Is(err, agentdial.ErrDeviceIdentityRefused) || !agentdial.BlocksUnauthenticatedFallback(err) {
		t.Errorf("err = %v changed type; only its wording and class may change", err)
	}
	var failure *agentdial.NoAuthenticatedEndpointError
	if !errors.As(err, &failure) || failure.CertSeen || failure.PinKey != "orin.local" || failure.PinnedKey != "orin.local" ||
		!reflect.DeepEqual(failure.Candidates, []string{addr}) {
		t.Errorf("refusal = %+v; enrollment trust recovery depends on its target", failure)
	}
	// The recovery ladder treats it as it did before: no clock proof, no
	// certificate refresh, no retry, and the same branch as any pinned refusal
	// in connectToAgentDirect and resolveTargetInner.
	if stopConnectionRecovery(err) || errors.Is(err, agentdial.ErrProvisionedAgentUnauthorized) || agentdial.IsClockSkewSuspectError(err) ||
		agentdial.IsCertRefreshableError(err) || agentdial.IsReachabilityTimeoutError(err) || agentdial.IsTLSCertificateError(err) {
		t.Errorf("err = %v would take a different recovery path than the pinned refusal it wraps", err)
	}
}

// TestPinnedUnprovisionedDeviceIsToldHowToUnpin is WDY-3974 end to end. The
// device was reset to unprovisioned (unenrolled, reflashed, factory reset): its
// plaintext port answers and its mTLS port is closed. The ladder's TLS probe of
// the plaintext port is answered in plaintext, which is the one piece of
// evidence that separates this from an unreachable device.
//
// The old refusal folded that address's two ports into the mTLS port's
// "connection refused" and told the user unpinning was not the fix — when an
// intentional reset is exactly what unpinning is for. The refusal must still
// refuse, still never dial plaintext, and only change what it says.
func TestPinnedUnprovisionedDeviceIsToldHowToUnpin(t *testing.T) {
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		"orin": {OrgID: 7, CloudGRPC: "grpc.wendy.dev:443", AssetID: "42", Source: config.PinSourceLAN},
	}})
	setPinCache(t)
	origPlaintext := cliDial.ConnectPlaintext
	cliDial.ConnectPlaintext = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Error("a pinned host was dialled in plaintext")
		return nil, errors.New("plaintext forbidden")
	}
	t.Cleanup(func() { cliDial.ConnectPlaintext = origPlaintext })

	// An unprovisioned agent: plaintext gRPC on the port, nothing on port+1.
	addr := deadAgentAddr(t)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	server := grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	host, portText, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portText)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, _, err := cliDial.WithCerts(ctx, cliDial.NewTarget("orin.local", addr), []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if conn != nil {
		conn.Close()
		t.Fatal("a pinned device that answered unprovisioned was connected to")
	}
	var failure *agentdial.NoAuthenticatedEndpointError
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want the pinned-host refusal", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"now answers as a device that is not enrolled",
		"reinstalled or reset",
		agentdial.ChangedIdentityStep,
		addr + " answered without TLS",
		fmt.Sprintf("%s (port %d: answered without TLS; port %d: connection refused)", host, port, port+1),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal is missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "not the fix") {
		t.Errorf("the device answered, unprovisioned; telling the user unpinning is not the fix sends them away from the recovery:\n%s", msg)
	}
	if strings.Contains(msg, "no agent answered") {
		t.Errorf("its only address answered; there is no silent address to warn about:\n%s", msg)
	}
	var styled interface {
		error
		PinMessage(*agentdial.PinStyle) string
	}
	if !errors.As(err, &styled) || !strings.Contains(styled.PinMessage(pinStyle), agentdial.ChangedIdentityStep) {
		t.Errorf("styled rendering lost the recovery command:\n%v", err)
	}
	// Still the same refusal to every caller that branches on it: enrollment's
	// explicit trust prompt, the BLE gate and error classification.
	if !errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint) || errors.Is(err, agentdial.ErrDeviceIdentityRefused) || !agentdial.BlocksUnauthenticatedFallback(err) {
		t.Errorf("err = %v changed type; only its wording may change", err)
	}
	if failure.CertSeen || failure.PinnedKey != "orin.local" {
		t.Errorf("certSeen = %v, pinnedKey = %q; enrollment trust recovery depends on both", failure.CertSeen, failure.PinnedKey)
	}
}

// The unpin guidance rests on one piece of evidence — an address answered the
// TLS probe in plaintext — and every other outcome keeps the reachability
// wording that tells the user not to unpin.
func TestPinnedRefusalOffersUnpinOnlyWhenTheDeviceAnsweredWithoutTLS(t *testing.T) {
	const notTLS = `rpc error: code = Unavailable desc = connection error: desc = "transport: authentication handshake failed: tls: first record does not look like a TLS handshake"`
	refused := func(addr string) error {
		return fmt.Errorf(`rpc error: code = Unavailable desc = connection error: desc = "transport: Error while dialing: dial tcp %s: connect: connection refused"`, addr)
	}
	candidates := []string{"169.254.213.32:50051", "[fe80::5741:1%en17]:50051"}
	// The report's shape: two certificates tried against the plaintext port,
	// then the mTLS port refuses; the link-local IPv6 address refuses on both.
	answered := []agentdial.AttemptError{
		{Addr: "169.254.213.32:50051", Err: errors.New(notTLS)},
		{Addr: "169.254.213.32:50051", Err: errors.New(notTLS)},
		{Addr: "169.254.213.32:50052", Err: refused("169.254.213.32:50052")},
		{Addr: "[fe80::5741:1%en17]:50051", Err: refused("[fe80::5741:1%en17]:50051")},
		{Addr: "[fe80::5741:1%en17]:50052", Err: refused("[fe80::5741:1%en17]:50052")},
	}
	silent := []agentdial.AttemptError{
		{Addr: "169.254.213.32:50051", Err: refused("169.254.213.32:50051")},
		{Addr: "169.254.213.32:50052", Err: refused("169.254.213.32:50052")},
	}
	answeredEverywhere := []agentdial.AttemptError{
		{Addr: "169.254.213.32:50051", Err: errors.New(notTLS)},
		{Addr: "169.254.213.32:50052", Err: refused("169.254.213.32:50052")},
		{Addr: "[fe80::5741:1%en17]:50051", Err: errors.New(notTLS)},
		{Addr: "[fe80::5741:1%en17]:50052", Err: refused("[fe80::5741:1%en17]:50052")},
	}
	for _, tc := range []struct {
		name      string
		attempts  []agentdial.AttemptError
		certSeen  bool
		wantUnpin bool
		want      []string
		notWant   []string
	}{
		{
			name: "plaintext port answered", attempts: answered, wantUnpin: true,
			want: []string{
				"169.254.213.32:50051 answered without TLS",
				"169.254.213.32 (port 50051: answered without TLS; port 50052: connection refused)",
				"fe80::5741:1%en17 (connection refused)",
				// The other address was silent, so the answering one may be a
				// stale record pointing at another machine.
				"no agent answered at fe80::5741:1%en17. If 169.254.213.32 is no longer this device's address (a stale DNS or mDNS record)",
			},
		},
		{
			name: "every address answered without TLS", attempts: answeredEverywhere, wantUnpin: true,
			want:    []string{"169.254.213.32:50051, [fe80::5741:1%en17]:50051 answered without TLS"},
			notWant: []string{"no agent answered", "stale DNS"},
		},
		{name: "nothing answered", attempts: silent, want: []string{"not the fix", "169.254.213.32 (connection refused)"}},
		{name: "a certificate was refused too", attempts: answered, certSeen: true, want: []string{"not the fix", "present a certificate"}},
		{name: "no certificate to try", want: []string{"not the fix", "no usable client certificate"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := agentdial.PinnedHostNoAuthenticatedEndpointError("wendyos-hack-device-7.local", candidates, tc.attempts, tc.certSeen)
			msg := failure.Error()
			if got := strings.Contains(msg, agentdial.ChangedIdentityStep) && failure.Accept != nil; got != tc.wantUnpin {
				t.Errorf("offers confirmation = %v, want %v:\n%s", got, tc.wantUnpin, msg)
			}
			// Only the unprovisioned refusal carries a styled rendering: the CLI
			// entry point restyles anything in the chain that has one, and a
			// reachability refusal must keep the plain rendering.
			var styled interface {
				error
				PinMessage(*agentdial.PinStyle) string
			}
			if got := errors.As(error(failure), &styled); got != tc.wantUnpin {
				t.Errorf("styled rendering = %v, want %v", got, tc.wantUnpin)
			}
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("message is missing %q:\n%s", want, msg)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(msg, notWant) {
					t.Errorf("message has %q:\n%s", notWant, msg)
				}
			}
			if !errors.Is(failure, agentdial.ErrNoAuthenticatedEndpoint) || failure.CertSeen != tc.certSeen || !reflect.DeepEqual(failure.Candidates, candidates) {
				t.Errorf("refusal lost its type or recovery state: %+v", failure)
			}
		})
	}
}

// TestLadderWalksEveryCandidateAddress is the other half of the bug: resolution
// legitimately returns several addresses and the ladder used to try exactly one.
//
// Every candidate here is dead, so the assertion is on the ladder's own account
// of where it looked — which is also what the user is shown. A ladder that stops
// at the first address cannot name the rest.
func TestLadderWalksEveryCandidateAddress(t *testing.T) {
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		"orin": {OrgID: 7, CloudGRPC: "grpc.wendy.dev:443", AssetID: "42", Source: config.PinSourceLAN},
	}})
	setPinCache(t)

	// The report's own shape: one IPv4 address plus two ULA IPv6 addresses the
	// device is not actually reachable at. All three fail instantly.
	candidates := []string{
		deadLoopbackAddr(t, "127.0.0.1"),
		unroutableAddr(t, "fdc5:7daa::1", 50051),
		unroutableAddr(t, "fdc5:7daa::2", 50051),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	target := cliDial.NewTargetCandidates("orin.local", candidates)
	conn, _, err := cliDial.WithCerts(ctx, target, []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Fatal("ladder returned no error though every candidate address was dead")
	}

	msg := err.Error()
	for _, cand := range candidates {
		host, _, splitErr := net.SplitHostPort(cand)
		if splitErr != nil {
			t.Fatalf("split %q: %v", cand, splitErr)
		}
		if !strings.Contains(msg, host) {
			t.Errorf("address %s was never named in the failure, so the ladder never tried it:\n  %s", host, msg)
		}
	}
	// The family tally is what tells a user whose device is IPv4-only that the
	// CLI did in fact look there.
	if !strings.Contains(msg, "1 IPv4 and 2 IPv6") {
		t.Errorf("error must tally the families actually tried:\n  %s", msg)
	}
}

// TestLadderStopsAtIdentityRefusalWithoutTryingMoreAddresses is the security
// regression guard for the candidate walk.
//
// "Try the next address" is the right response to silence. It is the WRONG
// response to a device that answered and identified itself as somebody else:
// walking on would keep dialing until some address produced a peer we accepted,
// which is a same-CA-host redirect with extra steps. The refusal must outrank
// the walk.
func TestLadderStopsAtIdentityRefusalWithoutTryingMoreAddresses(t *testing.T) {
	setTempConfig(t, &config.Config{}) // expected identity is supplied by the caller
	setPinCache(t)

	var identityChecks atomic.Int32
	origMismatch := cliDial.IdentityMismatch
	cliDial.IdentityMismatch = func(*grpcclient.AgentConnection) (*certs.IdentityMismatchError, bool) {
		identityChecks.Add(1)
		return &certs.IdentityMismatchError{WantOrg: 7, WantAsset: "42", GotOrg: 7, GotAsset: "43"}, true
	}
	plaintextCalls := 0
	origPlaintext := cliDial.ConnectPlaintext
	cliDial.ConnectPlaintext = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		plaintextCalls++
		return grpcclient.NewFromConn(nil), nil
	}
	t.Cleanup(func() {
		cliDial.IdentityMismatch = origMismatch
		cliDial.ConnectPlaintext = origPlaintext
	})

	live := startPlaintextVersionAgent(t)
	// A live first address (so a handshake happens and the mismatch is read)
	// followed by two more the walk must never reach.
	candidates := []string{
		live,
		deadLoopbackAddr(t, "127.0.0.1"),
		deadLoopbackAddr(t, "127.0.0.1"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	target := cliDial.NewTargetCandidates("orin.local", candidates)
	target.Expected = &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}
	conn, _, err := cliDial.WithCerts(ctx, target, []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if conn != nil {
		conn.Close()
	}

	if err == nil {
		t.Fatal("a wrong-device abort produced no error")
	}
	if !errors.Is(err, agentdial.ErrDeviceIdentityRefused) {
		t.Fatalf("err = %v, want an identity refusal", err)
	}
	if got := identityChecks.Load(); got != 1 {
		t.Errorf("identity checked %d times, want only the first candidate", got)
	}
	if plaintextCalls != 0 {
		t.Errorf("plaintext rung attempted %d times after a wrong-device abort", plaintextCalls)
	}
	// The abort happened at the first address, so the later ones must be absent
	// from the diagnosis entirely.
	for _, cand := range candidates[1:] {
		if strings.Contains(err.Error(), cand) {
			t.Errorf("the walk continued to %s after a wrong-device abort:\n  %s", cand, err.Error())
		}
	}
	// A genuine mismatch can be confirmed interactively — here the identity
	// really was compared and really did not match.
	if !strings.Contains(err.Error(), agentdial.ChangedIdentityStep) {
		t.Errorf("a real mismatch must say how to accept the new identity:\n  %s", err.Error())
	}
}

// TestResolveAddrCandidates_ReturnsEveryAddressIPv4First pins the resolution
// half: the woof.local shape from the original report, where the name answers to
// two ULA IPv6 addresses and one IPv4, and only the IPv4 is routable.
//
// Every address must come back — the old single-address form returned one and
// discarded the rest, which is what made one stale record fatal — ordered so the
// most likely to work is dialled first.
func TestResolveAddrCandidates_ReturnsEveryAddressIPv4First(t *testing.T) {
	orig, origBrowse := cliDial.LookupHost, cliDial.BrowseLAN
	t.Cleanup(func() { cliDial.LookupHost, cliDial.BrowseLAN = orig, origBrowse })
	// The user's discovery cache can request an interface browse even after a
	// successful OS lookup. Keep this unit test independent of live LAN devices.
	cliDial.BrowseLAN = func(context.Context, time.Duration) ([]models.LANDevice, error) {
		return nil, nil
	}
	cliDial.LookupHost = func(context.Context, string) ([]string, error) {
		return []string{"fdc5:7daa::1", "fdc5:7daa::2", "192.168.0.107"}, nil
	}

	got := cliDial.ResolveAddrCandidates(context.Background(), "woof.local:50051")
	want := []string{"192.168.0.107:50051", "[fdc5:7daa::1]:50051", "[fdc5:7daa::2]:50051"}
	if len(got) != len(want) {
		t.Fatalf("resolveAddrCandidates = %v, want all %d addresses %v", got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("resolveAddrCandidates = %v, want %v", got, want)
		}
	}

	// resolveAddrOnce stays the first of the list, so every existing caller
	// keeps the IPv4-preferred single address it already relied on.
	if first := cliDial.ResolveAddrOnce(context.Background(), "woof.local:50051"); first != want[0] {
		t.Fatalf("resolveAddrOnce = %q, want %q", first, want[0])
	}
}

// The mDNS browse is the only way the shipped CLI resolves a ".local" name
// (built CGO_ENABLED=0, so the pure Go resolver never consults mDNS), and it had
// no address preference at all — it returned whichever record the browse
// surfaced first. It must now yield every match, ordered.
func TestResolveAddrCandidates_MDNSBrowseYieldsEveryMatchOrdered(t *testing.T) {
	origLookup, origBrowse := cliDial.LookupHost, cliDial.BrowseLAN
	t.Cleanup(func() { cliDial.LookupHost, cliDial.BrowseLAN = origLookup, origBrowse })

	cliDial.LookupHost = func(context.Context, string) ([]string, error) {
		return nil, errors.New("no such host")
	}
	cliDial.BrowseLAN = func(context.Context, time.Duration) ([]models.LANDevice, error) {
		return []models.LANDevice{
			{Hostname: "woof.local", IPAddress: "fdc5:7daa::1"},
			{Hostname: "other.local", IPAddress: "10.9.9.9"},
			{Hostname: "woof.local", IPAddress: "192.168.0.107"},
		}, nil
	}

	got := cliDial.ResolveAddrCandidates(context.Background(), "woof.local:50051")
	want := []string{"192.168.0.107:50051", "[fdc5:7daa::1]:50051"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("resolveAddrCandidates via mDNS = %v, want %v (IPv4 first, other.local excluded)", got, want)
	}
}

func TestOrderDialCandidates(t *testing.T) {
	t.Run("routable IPv6 outranks link-local and ULA", func(t *testing.T) {
		got := agentdial.OrderDialCandidates([]string{"fe80::1", "fdc5::1", "2606:4700::1"})
		want := []string{"2606:4700::1", "fe80::1", "fdc5::1"}
		if len(got) != len(want) {
			t.Fatalf("orderDialCandidates = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("orderDialCandidates = %v, want %v", got, want)
			}
		}
	})
	t.Run("IPv4 outranks every IPv6", func(t *testing.T) {
		got := agentdial.OrderDialCandidates([]string{"2606:4700::1", "192.168.0.107", "fdc5::1"})
		if len(got) != 3 || got[0] != "192.168.0.107" {
			t.Fatalf("orderDialCandidates = %v, want the IPv4 address first", got)
		}
	})
	t.Run("duplicates and unparseable entries are dropped", func(t *testing.T) {
		got := agentdial.OrderDialCandidates([]string{"10.0.0.1", "10.0.0.1", "", "not-an-ip"})
		if len(got) != 1 || got[0] != "10.0.0.1" {
			t.Fatalf("orderDialCandidates = %v, want exactly one usable address", got)
		}
	})
	t.Run("the walk is bounded", func(t *testing.T) {
		many := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5"}
		if got := agentdial.OrderDialCandidates(many); len(got) != agentdial.MaxDialCandidates {
			t.Fatalf("orderDialCandidates returned %d addresses, want the walk capped at %d", len(got), agentdial.MaxDialCandidates)
		}
	})
	t.Run("a zoned link-local address survives", func(t *testing.T) {
		got := agentdial.OrderDialCandidates([]string{"fe80::1%en0"})
		if len(got) != 1 || got[0] != "fe80::1%en0" {
			t.Fatalf("orderDialCandidates = %v, want the zone preserved (USB link-local dials rely on it)", got)
		}
	})
}

func TestOrderRoutedDialCandidatesPrefersEthernetBeforeCandidateCap(t *testing.T) {
	original := cliDial.CandidatePreference
	cliDial.CandidatePreference = func(ip string) agentdial.RoutePreference {
		if ip == "10.0.0.4" {
			return agentdial.RouteWired
		}
		return agentdial.RouteWireless
	}
	t.Cleanup(func() { cliDial.CandidatePreference = original })

	got := cliDial.OrderRoutedDialCandidates([]string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}, nil)
	want := []string{"10.0.0.4", "10.0.0.1", "10.0.0.2"}
	if len(got) != len(want) {
		t.Fatalf("orderRoutedDialCandidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderRoutedDialCandidates = %v, want %v", got, want)
		}
	}
}

func TestCachedWiFiAddressDoesNotBypassFreshResolution(t *testing.T) {
	original := cliDial.InterfacePreference
	originalRoute := cliDial.RouteInterface
	t.Cleanup(func() {
		cliDial.InterfacePreference = original
		cliDial.RouteInterface = originalRoute
	})
	cliDial.RouteInterface = func(string) string { return "en0" }

	cliDial.InterfacePreference = func(string) agentdial.RoutePreference { return agentdial.RouteWireless }
	if cliDial.ShouldUseCachedDeviceAddress("en0", "192.168.1.20") {
		t.Fatal("a cached Wi-Fi route must not suppress fresh multi-address resolution")
	}
	cliDial.InterfacePreference = func(string) agentdial.RoutePreference { return agentdial.RouteWired }
	if !cliDial.ShouldUseCachedDeviceAddress("en0", "192.168.1.30") {
		t.Fatal("a cached wired route should retain the last-known-good fast path")
	}
	cliDial.InterfacePreference = func(string) agentdial.RoutePreference { return agentdial.RouteUnknown }
	if !cliDial.ShouldUseCachedDeviceAddress("", "192.168.1.40") {
		t.Fatal("a legacy cache row with no interface metadata should retain the fast path")
	}

	cliDial.InterfacePreference = func(name string) agentdial.RoutePreference {
		if name == "en7" {
			return agentdial.RouteWired
		}
		return agentdial.RouteWireless
	}
	if cliDial.ShouldUseCachedDeviceAddress("en7", "192.168.1.50") {
		t.Fatal("a cached address routed over en0 must not be trusted merely because its sighting was labelled en7")
	}
}

// deadLoopbackAddr reserves and releases two consecutive ports on a loopback
// host, so both the address itself and its port+1 mTLS rung refuse instantly
// rather than hanging. It skips rather than fails when the host cannot be bound
// — an environment with no IPv6 loopback must not turn this into a red build.
func deadLoopbackAddr(t *testing.T, host string) string {
	t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		first, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			t.Skipf("cannot listen on %s (%v); this environment cannot exercise the walk", host, err)
		}
		port := first.Addr().(*net.TCPAddr).Port
		second, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port+1)))
		first.Close()
		if err != nil {
			continue // port+1 taken; try another pair
		}
		second.Close()
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	t.Fatalf("could not find two consecutive free ports on %s", host)
	return ""
}

// unroutableAddr returns an address that fails to connect immediately, and skips
// the test if this host can somehow reach it.
//
// The candidate walk needs several DISTINCT dead hosts, and the obvious choice —
// extra 127/8 aliases — is wrong: macOS cannot bind them and, worse, connects to
// them time out after seconds instead of refusing, which would make the walk's
// cost the thing under test rather than its behaviour. An unrouted ULA IPv6
// address refuses instantly ("no route to host") on an ordinary LAN, and is also
// the exact shape of the report this fixes: a name answering to ULA IPv6
// addresses the device is not actually reachable at.
func unroutableAddr(t *testing.T, host string, port int) string {
	t.Helper()
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Skipf("%s is reachable here; this environment cannot exercise the walk", addr)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Skipf("%s takes %v to fail here rather than refusing outright; the walk would be timing-dependent", addr, elapsed)
	}
	return addr
}

// TestPrimaryRejectedOurCertIgnoresOtherCandidates is the truth table for the
// one decision the candidate walk must NOT influence.
//
// Whether the plaintext rung is offered is a question about target.Addr, the
// only address that rung dials. When the buckets were walk-wide instead, both
// directions broke: one unreachable extra candidate added a non-cert failure and
// un-suppressed the rung, handing out an unauthenticated connection where a
// single address would have refused; and one black-holed extra candidate (whose
// TLS handshake times out, which isCertRejectionError counts as a rejection)
// suppressed the rung for a primary that had legitimately earned it.
func TestPrimaryRejectedOurCertIgnoresOtherCandidates(t *testing.T) {
	cases := []struct {
		name string
		walk agentdial.Walk
		want bool
	}{
		{"nothing failed", agentdial.Walk{}, false},
		{"primary's own port rejected our cert", agentdial.Walk{PrimaryOwnPortCertReject: true}, true},
		{"every primary mTLS-port failure was a cert rejection", agentdial.Walk{PrimaryMTLSPortCertFails: 2}, true},
		{"primary was merely unreachable", agentdial.Walk{PrimaryMTLSPortNonCertFails: 2}, false},
		{
			"a primary that was partly unreachable is not a rejection",
			agentdial.Walk{PrimaryMTLSPortCertFails: 1, PrimaryMTLSPortNonCertFails: 1},
			false,
		},
		{
			"another candidate's cert rejection does not suppress the rung",
			agentdial.Walk{AnyCertRejection: true},
			false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.walk.PrimaryRejectedOurCert(); got != c.want {
				t.Fatalf("primaryRejectedOurCert() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestDialAddrScopesBucketsToThePrimary guards the mechanism behind the truth
// table above: identical failures at the same address must move the suppression
// buckets when that address is the primary and must not when it is not.
//
// Without this, nothing catches the buckets silently going walk-wide again — the
// end-to-end tests cannot, because reproducing the harmful direction needs an
// address whose TLS handshake TIMES OUT (which isCertRejectionError counts as a
// rejection) rather than one that refuses instantly, and a test that waits out a
// handshake budget to prove it is a test that gets deleted for being slow.
func TestDialAddrScopesBucketsToThePrimary(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)

	dead := deadLoopbackAddr(t, "127.0.0.1")
	newWalk := func() *agentdial.Walk {
		return &agentdial.Walk{
			Target:     agentdial.Target{Addr: dead, Expected: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}},
			AllCerts:   []config.CertificateInfo{selfSignedCLICert(t, 7)},
			ProbeOrder: []int{0},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	asPrimary := newWalk()
	if conn, refusal := asPrimary.DialAddr(ctx, dead, true); conn != nil || refusal != nil {
		t.Fatalf("dialAddr(primary) = (%v, %v), want nothing answered", conn, refusal)
	}
	notPrimary := newWalk()
	if conn, refusal := notPrimary.DialAddr(ctx, dead, false); conn != nil || refusal != nil {
		t.Fatalf("dialAddr(non-primary) = (%v, %v), want nothing answered", conn, refusal)
	}

	// The primary run accounts for its failures and records its own last error.
	if asPrimary.PrimaryMTLSPortCertFails+asPrimary.PrimaryMTLSPortNonCertFails == 0 {
		t.Error("the primary's failures were not accounted for in its own buckets")
	}
	if asPrimary.PrimaryLastErr == nil {
		t.Error("primaryLastErr = nil, want the primary's failure kept for chooseRejectionError")
	}
	// The non-primary run must touch none of it, while still logging the attempt
	// so the unreachable message can name the address.
	if notPrimary.PrimaryOwnPortCertReject ||
		notPrimary.PrimaryMTLSPortCertFails != 0 ||
		notPrimary.PrimaryMTLSPortNonCertFails != 0 ||
		notPrimary.PrimaryLastErr != nil {
		t.Errorf("a non-primary candidate voted on the primary's verdict: %+v", notPrimary)
	}
	if len(notPrimary.Attempts) == 0 {
		t.Error("a non-primary candidate logged no attempt, so the failure could not name it")
	}
	if notPrimary.LastMTLSErr == nil {
		t.Error("lastMTLSErr = nil, want every candidate's failure kept for diagnostics")
	}
}

// A reachable plaintext agent and an extra dead candidate cannot authorize a
// downgrade: with no saved identity the plaintext answer must prove it is an
// unenrolled device, and an expected identity still forbids plaintext when no
// candidate authenticates it.
func TestExtraDeadCandidateDoesNotEnablePlaintextFallback(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)

	live := startPlaintextVersionAgent(t)

	plaintextAddrs := []string{}
	origPlaintext := cliDial.ConnectPlaintext
	cliDial.ConnectPlaintext = func(_ context.Context, address string) (*grpcclient.AgentConnection, error) {
		plaintextAddrs = append(plaintextAddrs, address)
		return grpcclient.NewFromConn(nil), nil
	}
	t.Cleanup(func() { cliDial.ConnectPlaintext = origPlaintext })

	candidates := []string{live, deadLoopbackAddr(t, "127.0.0.1")}
	clientCerts := []config.CertificateInfo{selfSignedCLICert(t, 7)}
	for _, tc := range []struct {
		name     string
		expected *certs.WendyIdentity
		wantErr  error
	}{
		{"missing identity", nil, nil},
		{"expected identity", &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}, agentdial.ErrNoAuthenticatedEndpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plaintextAddrs = nil
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			target := cliDial.NewTargetCandidates("orin.local", candidates)
			target.Expected = tc.expected
			conn, _, err := cliDial.WithCerts(ctx, target, clientCerts)
			if conn != nil {
				conn.Close()
				t.Fatal("connected without an authenticated device identity")
			}
			if tc.wantErr == nil {
				// The fake plaintext connection cannot report NotProvisioned.
				if err == nil {
					t.Fatal("unproven plaintext answer was accepted")
				}
				return
			}
			if !errors.Is(err, tc.wantErr) || !agentdial.BlocksUnauthenticatedFallback(err) {
				t.Fatalf("err = %v, want %v blocking unauthenticated fallback", err, tc.wantErr)
			}
			if len(plaintextAddrs) != 0 {
				t.Fatalf("plaintext rung dialled %v, want no attempts", plaintextAddrs)
			}
		})
	}
}

// The tally folds by address so two ports on one address count once, but a
// link-local address is identified by its zone as much as by its digits: two
// interfaces carrying fe80::1 are two places to dial, and describeDialAttempts
// lists them as two. Folding the zone away made the summary say "1 IPv6" under a
// list of two — the reader is then told the count and shown a contradiction.
func TestAddrFamilyCountsKeepsZonesApartAndFoldsPorts(t *testing.T) {
	cases := []struct {
		name   string
		addrs  []string
		v4, v6 int
	}{
		{
			name:  "same link-local on two interfaces counts twice",
			addrs: []string{"[fe80::1%en0]:50051", "[fe80::1%en1]:50051"},
			v6:    2,
		},
		{
			name:  "one zoned address on two ports counts once",
			addrs: []string{"[fe80::1%en0]:50051", "[fe80::1%en0]:50052"},
			v6:    1,
		},
		{
			name:  "mixed families, ports folded",
			addrs: []string{"10.0.0.5:50051", "10.0.0.5:50052", "[fdc5::1]:50051", "[fe80::1%en0]:50051"},
			v4:    1,
			v6:    2,
		},
		{
			name:  "unresolved names are not counted as either family",
			addrs: []string{"woof.local:50051"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v4, v6 := agentdial.AddrFamilyCounts(c.addrs)
			if v4 != c.v4 || v6 != c.v6 {
				t.Errorf("addrFamilyCounts(%v) = (%d, %d), want (%d, %d)", c.addrs, v4, v6, c.v4, c.v6)
			}
		})
	}
}

func TestDescribeAddrFamilies(t *testing.T) {
	cases := []struct {
		v4, v6 int
		want   string
	}{
		{1, 0, "1 IPv4 address"},
		{0, 2, "2 IPv6 addresses"},
		{1, 2, "1 IPv4 and 2 IPv6 addresses"},
		{0, 0, "no resolved addresses"},
	}
	for _, c := range cases {
		if got := agentdial.DescribeAddrFamilies(c.v4, c.v6); got != c.want {
			t.Errorf("describeAddrFamilies(%d, %d) = %q, want %q", c.v4, c.v6, got, c.want)
		}
	}
}

// The attempt log carries one entry per address AND port; the message must fold
// them by address, or three addresses read as six places we looked and the tally
// contradicts the list.
func TestDescribeDialAttemptsFoldsPortsByAddress(t *testing.T) {
	attempts := []agentdial.AttemptError{
		{Addr: "10.0.0.5:50051", Err: errors.New("connection refused")},
		{Addr: "10.0.0.5:50052", Err: errors.New("connection refused")},
		{Addr: "[fdc5::1]:50051", Err: errors.New("no route to host")},
	}
	got := agentdial.DescribeDialAttempts(attempts)
	if len(got) != 2 {
		t.Fatalf("describeDialAttempts = %v, want one entry per address (2), not per rung", got)
	}
	if !strings.HasPrefix(got[0], "10.0.0.5 (") || !strings.HasPrefix(got[1], "fdc5::1 (") {
		t.Fatalf("describeDialAttempts = %v, want each address with its reason", got)
	}
	if !strings.Contains(got[1], "no route to host") {
		t.Fatalf("describeDialAttempts = %v, want the last reason for each address", got)
	}
}

// Folding by address must not fold the ports' outcomes into one: an address
// whose plaintext port answered and whose mTLS port refused is not an address
// that refused (WDY-3974). Within one port, the last failure still wins.
func TestDescribeDialAttemptsKeepsEachPortsOutcome(t *testing.T) {
	notTLS := errors.New(`transport: authentication handshake failed: tls: first record does not look like a TLS handshake`)
	got := agentdial.DescribeDialAttempts([]agentdial.AttemptError{
		{Addr: "10.0.0.5:50051", Err: errors.New("no route to host")},
		{Addr: "10.0.0.5:50051", Err: notTLS},
		{Addr: "10.0.0.5:50052", Err: errors.New("connection refused")},
		{Addr: "[fe80::1%en0]:50051", Err: errors.New("connection refused")},
		{Addr: "[fe80::1%en0]:50052", Err: errors.New("connection refused")},
	})
	want := []string{
		"10.0.0.5 (port 50051: answered without TLS; port 50052: connection refused)",
		"fe80::1%en0 (connection refused)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("describeDialAttempts = %q, want %q", got, want)
	}
}

func TestCondenseDialReasonSurfacesTheTransportCause(t *testing.T) {
	// The real shape: the two words that matter are at the very end, so a plain
	// length cap would keep only boilerplate.
	grpcErr := `rpc error: code = Unavailable desc = connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.5:50051: connect: connection refused"`
	if got := agentdial.CondenseDialReason(grpcErr); got != "connection refused" {
		t.Errorf("condenseDialReason = %q, want the transport cause", got)
	}
	if got := agentdial.CondenseDialReason(`... dial tcp [fdc5::1]:50051: connect: no route to host"`); got != "no route to host" {
		t.Errorf("condenseDialReason = %q, want %q", got, "no route to host")
	}
	if got := agentdial.CondenseDialReason("connection\n  refused"); got != "connection refused" {
		t.Errorf("condenseDialReason = %q, want the whitespace flattened", got)
	}
	// Anything unrecognised still gets flattened and bounded rather than dumped.
	long := agentdial.CondenseDialReason(strings.Repeat("zq ", 500))
	if len([]rune(long)) > 95 {
		t.Errorf("condenseDialReason returned %d chars, want a bounded clause", len([]rune(long)))
	}
}

// A dialTarget built the old way — one address, no Candidates — must behave
// exactly as it did before the walk existed. Every existing caller does this.
func TestDialCandidatesDefaultsToTheSingleAddress(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)

	single := cliDial.NewTarget("orin.local", "10.0.0.9:50051")
	if got := single.DialCandidates(); len(got) != 1 || got[0] != "10.0.0.9:50051" {
		t.Fatalf("dialCandidates = %v, want just the single address", got)
	}
	if single.Candidates != nil {
		t.Errorf("Candidates = %v, want nil for a single-address target", single.Candidates)
	}

	multi := cliDial.NewTargetCandidates("orin.local", []string{"10.0.0.9:50051", "10.0.0.8:50051"})
	if multi.Addr != "10.0.0.9:50051" {
		t.Errorf("Addr = %q, want the first candidate to stay the primary address", multi.Addr)
	}
	if got := multi.DialCandidates(); len(got) != 2 {
		t.Errorf("dialCandidates = %v, want both addresses", got)
	}

	if got := (agentdial.Target{}).DialCandidates(); got != nil {
		t.Errorf("dialCandidates on an empty target = %v, want nil", got)
	}
}

// connectWithAutoTLSDiagnostics must hand the ladder every address a cache-miss
// resolution produced, not just the first — otherwise the walk is unreachable
// from the path almost every command takes.
func TestConnectWithAutoTLSDiagnostics_PassesAllResolvedCandidatesToLadder(t *testing.T) {
	setTempConfig(t, &config.Config{})

	origLoad, origLookup, origLadder := cliDial.LoadCache, cliDial.LookupHost, cliDial.DialTarget
	t.Cleanup(func() {
		cliDial.LoadCache, cliDial.LookupHost, cliDial.DialTarget = origLoad, origLookup, origLadder
	})

	// Empty cache, so this is the cache-miss resolution path.
	cachePath := filepath.Join(t.TempDir(), "devices.json")
	cliDial.LoadCache = func() (*discoverycache.Cache, error) { return discoverycache.LoadFrom(cachePath) }

	cliDial.LookupHost = func(context.Context, string) ([]string, error) {
		return []string{"fdc5:7daa::1", "192.168.0.107"}, nil
	}

	var seen []string
	cliDial.DialTarget = func(_ context.Context, target agentdial.Target) (*grpcclient.AgentConnection, error, error) {
		seen = target.DialCandidates()
		return nil, nil, errors.New("connection refused")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := cliDial.Connect(ctx, "woof.local:50051"); err == nil {
		t.Fatal("expected the dial failure to surface")
	}

	want := []string{"192.168.0.107:50051", "[fdc5:7daa::1]:50051"}
	if len(seen) != len(want) {
		t.Fatalf("ladder received %v, want every resolved address %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("ladder received %v, want %v", seen, want)
		}
	}
}
