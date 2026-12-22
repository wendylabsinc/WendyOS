package agentdial

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/unpin"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
)

// Target carries what the ladder needs to know about *who* it is dialing,
// not just where. Before this, the ladder took a bare address, so the identity
// the user asked for was gone by the time a certificate arrived — which is
// exactly what let a spoofed mDNS answer redirect a connection to another
// same-CA host.
type Target struct {
	pinErr error
	// PinKey is the name the user asked for (--device value or the picker's
	// device name) — never the resolved IP, which changes on
	// ordinary DHCP churn and would train users to unpin reflexively. An empty
	// PinKey cannot supply an expected identity for an enrolled-device dial.
	PinKey string
	// PinnedKey is the selected-name key holding the saved binding. Empty
	// when that name has no binding. Refusals use it for recovery guidance.
	PinnedKey string
	// Addr is the host:port actually dialed, and the first of Candidates when
	// there are several. It stays the single "primary" address so every caller
	// and diagnostic that only ever wanted one address keeps working.
	Addr string
	// A discovered endpoint explicitly advertising mTLS has no plaintext rung.
	RequiresMTLS bool
	// Candidates are every address this dial may try, in the order to try them
	// (see orderDialCandidates: IPv4, then routable IPv6, then link-local/ULA).
	// Empty means "just Addr" — read it through dialCandidates, never directly.
	//
	// One name legitimately resolves to several addresses, and on a network that
	// hands out fresh DHCP leases the first one is regularly the wrong one. The
	// ladder used to be handed a single pre-resolved address, so a device that
	// was perfectly reachable at its second address was reported as unreachable
	// — and, when pinned, reported as an identity problem.
	Candidates []string
	// Expected constrains the peer certificate. Non-nil only when a pin (or a
	// cloud-seeded value) names a specific asset.
	Expected *certs.WendyIdentity
}

// DialCandidates returns the addresses the ladder must walk, always at least
// Addr. Candidates is consulted through here so that a hand-built dialTarget
// (and every existing caller that sets only Addr) behaves exactly as it did
// before multi-address dialing existed.
func (t Target) DialCandidates() []string {
	if len(t.Candidates) > 0 {
		return t.Candidates
	}
	if t.Addr == "" {
		return nil
	}
	return []string{t.Addr}
}

// RefusalKey is the name a refusal for this dial must print: the key the pin is
// filed under when one governs, else the name the user asked for. Falling back
// to PinKey keeps a hand-built dialTarget (and any future caller that sets only
// PinKey) naming something rather than an empty string.
func (t Target) RefusalKey() string {
	if t.PinnedKey != "" {
		return t.PinnedKey
	}
	return t.PinKey
}

// Err reports an error reading the selected identity. Dial and WithCerts
// return it before attempting any connection, including first contact.
func (t Target) Err() error { return t.pinErr }

// Pinned reports whether a pin governs this dial, answered entirely from what
// newDialTarget already resolved. A Pinned host has been reached over mTLS
// before, so the ladder must not offer it the plaintext rung.
//
// It reads the target rather than re-reading pin state because one connect must
// make ONE decision about what the pin says. The guard used to call back into
// the config for a second, independent answer, which could disagree with the
// first — a cloud seeding or an unpin landing from another process mid-ladder
// would have the plaintext rung consult a pin state that never produced this
// target's Expected or refusalKey. Deriving both from the same resolution makes
// that disagreement unrepresentable.
//
// PinnedKey is non-empty exactly when the selected name has a saved pin.
// Expected is deliberately not consulted: older organization-only pins still
// forbid plaintext even though they cannot supply a complete device identity.
func (t Target) Pinned() bool {
	return t.PinnedKey != ""
}

// NewTarget resolves the pin for pinKey and returns a target constrained by
// it. Only the selected name's saved binding supplies the expected identity;
// discovery supplies routing addresses, never alternate identity bindings.
func (driver *Dialer) NewTarget(pinKey, addr string) Target {
	return driver.NewTargetCandidates(pinKey, []string{addr})
}

// NewTargetCandidates is newDialTarget for a name that resolved to several
// addresses. The pin resolution is identical and deliberately so: which device
// is acceptable is decided once, from the name the user asked for, and cannot
// vary between candidates. Only the routing differs.
func (driver *Dialer) NewTargetCandidates(pinKey string, addrs []string) Target {
	target := Target{PinKey: pinKey}
	if len(addrs) > 0 {
		target.Addr = addrs[0]
		if len(addrs) > 1 {
			target.Candidates = addrs
		}
	}
	pin, key, ok, err := driver.governingPin(pinKey)
	target.pinErr = err
	if !ok {
		return target
	}
	target.PinnedKey = key
	target.Expected = ExpectedIdentityForPin(pin)
	return target
}

// GoverningPin reads the selected name's saved binding once, so TLS checks,
// plaintext refusal and recovery guidance all use the same pin state.
func (driver *Dialer) GoverningPin(pinKey string) (config.DevicePin, string, bool) {
	pin, key, ok, _ := driver.governingPin(pinKey)
	return pin, key, ok
}

func (driver *Dialer) governingPin(pinKey string) (config.DevicePin, string, bool, error) {
	if pinKey == "" {
		return config.DevicePin{}, "", false, nil
	}
	cfg, err := driver.LoadPinConfig()
	if err != nil {
		return config.DevicePin{}, "", false, fmt.Errorf("%w: read saved device identity: %w", errReadProfile, err)
	}
	pin, key, ok := LookupPin(cfg, pinKey)
	return pin, key, ok, nil
}

// PinKeyForAddr extracts the pin key from the address a caller was asked to
// reach, BEFORE any resolution: the host as the user named it. That is the same
// key enforceDevicePin records under, so the two agree on what "this device"
// means. A resolved IP is deliberately never used as a key — it changes on
// ordinary DHCP churn — but an address the user typed as a literal IP is the
// name they asked for, so it keys a pin like any other host.
//
// Loopback keeps the host key too: every local agent and port forward answers
// on it, but every alternative was worse -- an empty key reads as "unpinned"
// and disarms the guard against reaching a previously-authenticated host over
// plaintext, and a port-qualified key orphans the pins existing users already
// hold under the bare host, turning a mismatch into a silent first use. So
// 127.0.0.1:50061, localhost:50051 and [::1]:50051 are keyed 127.0.0.1,
// localhost and ::1, whatever the port.
//
// The one exception is a running local VM's own forward: the literal text
// 127.0.0.1 — the one address QEMU's user-mode forward binds — on the
// forwarded plaintext agent port of a running user-mode VM is keyed as that
// VM, vm:<name>, the key its alias already uses. That VM is known by name, so
// two VMs on different ports never share a pin, and a bare 127.0.0.1 pin never
// refuses a VM answering on its own forward — the same trust the alias gets
// (see connectSimulatorAgent). Nothing else maps to a VM: the mTLS port beside
// it is re-aimed at the agent port by the callers that dial it (see
// vmForwardDialAddr), localhost can resolve to ::1 first, ::1, 127.0.0.x and
// IPv4-mapped addresses are other sockets that something other than the VM can
// answer on, and "127.0.0.1." or a padded " 127.0.0.1" is not dialled as that
// address at all. Once the VM stops, its address is keyed 127.0.0.1 again; a
// typed connection to the VM also records its identity there, as the bare key
// always did (see typedVMBarePinKey).
func (driver *Dialer) PinKeyForAddr(addr string) string {
	return pintarget.PinKey(addr, driver.LoopbackVM)
}

// vmForwardHost is the only address a user-mode VM's agent forward listens on:
// the launcher binds hostfwd to 127.0.0.1 explicitly (vm.NetConfig's QEMU
// arguments), never to localhost, ::1 or the rest of 127/8.
const vmForwardHost = "127.0.0.1"

// RunningVMOnLoopbackPort reports which running user-mode VM forwards its
// plaintext agent port to port on 127.0.0.1. It is consulted for
// vmForwardHost only. The mTLS port beside it (AgentPort+1) does not name the
// VM: the dial ladder tries the given port and the one after it, and
// AgentPort+2 is not forwarded — something else can listen there — so a dial
// at AgentPort+1 is never made under the VM's key. A direct dial there is
// re-aimed at AgentPort first (vmForwardDialAddr); anything else keys it as
// the bare 127.0.0.1. A run record counts only while its VM holds the run lock
// (vm.Store.Status reaps stale ones), and two records claiming one port name no
// VM: the key then stays the bare host rather than a guess.
func (driver *Dialer) RunningVMOnLoopbackPort(port int) (string, bool) {
	return pintarget.RunningVM(port, driver.VMStatuses)
}

// runningVMAgentPort reports name's plaintext agent port while it runs in user
// mode — the port QEMU forwards on 127.0.0.1, with its mTLS port beside it.
func (driver *Dialer) runningVMAgentPort(name string) (int, bool) {
	return pintarget.RunningPort(name, driver.VMStatuses)
}

// TypedVMBarePinKey is the key a connection judged under pinKey, and dialled
// by a front door at dialAddr — the address the user typed — also records its
// accepted identity under (see recordTypedVMBarePin): the bare 127.0.0.1 when
// pinKey is a running VM's vm:<name> key reached at its literal 127.0.0.1
// forward. That is the key main judged and pinned the same typed connection
// under, so the address stays as pinned as main left it once the VM stops and
// pinKeyForAddr keys it as the bare host again.
//
// "" for every other connection: a vm:<name> key reached by its alias (the
// dialled address is then not a typed 127.0.0.1 one, and main never filed a
// bare pin for the alias), a connection some fallback substituted for the dial
// (dialAddr ""), and every key that already is the bare host or is not
// loopback at all.
func TypedVMBarePinKey(pinKey, dialAddr string) string {
	if !strings.HasPrefix(pinKey, VMDeviceIDPrefix) || dialAddr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(dialAddr)
	if err != nil || host != vmForwardHost {
		return ""
	}
	return vmForwardHost
}

// VMAgentForwardAddr maps a VM's mTLS forward, 127.0.0.1:AgentPort+1 — what
// conn.Addr holds after a provisioned connection, and so what a reconnect
// after an agent update passes — back to its plaintext agent forward. The
// dial ladder tries the given port and the one after it, so dialling the mTLS
// forward would also try AgentPort+2, which QEMU does not forward. Any other
// address, or a VM the store cannot place, is returned unchanged.
func (driver *Dialer) VMAgentForwardAddr(name, addr string) string {
	return pintarget.AgentForward(name, addr, driver.VMPort)
}

// VMForwardDialAddr is vmAgentForwardAddr for a direct dial that does not know
// it is reaching a VM: a typed --device address, or the conn.Addr a reconnect
// after an agent update dials. The literal forward address 127.0.0.1 on the
// mTLS port of a running user-mode VM (AgentPort+1, a port that is not itself
// a VM's agent port) becomes that VM's agent forward, 127.0.0.1:AgentPort, so
// the connection is keyed vm:<name> by pinKeyForAddr, exactly like a dial of
// the agent port or the vm:<name> alias.
//
// Keyed by its own port instead, the same running VM would be judged under the
// bare 127.0.0.1 key at its mTLS port and under vm:<name> at its agent port,
// and its ladder would also try AgentPort+2, which QEMU does not forward.
// Every other address is returned unchanged — without reading the VM store
// unless the host is the literal forward address.
func (driver *Dialer) VMForwardDialAddr(addr string) string {
	return pintarget.ForwardDial(addr, driver.LoopbackVM, driver.VMAgentForwardAddr)
}

// IsLoopbackHost reports whether host names this machine. "localhost" is
// matched by name because net.ParseIP does not resolve it, and it is the form
// people actually type at a forwarded port.
func IsLoopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ExpectedIdentityFor returns the asset identity pinned for pinKey, or nil when
// the host is unpinned or its pin predates asset ids. Enrolled-device mTLS
// refuses that missing binding; obtain it through trusted enrollment or Cloud
// inventory before connecting. Pre-provisioning plaintext is a separate path.
//
// Only a saved binding for the selected name can supply this identity.
// Unauthenticated discovery aliases cannot create or replace that binding.
func (driver *Dialer) ExpectedIdentityFor(pinKey string) *certs.WendyIdentity {
	pin, _, ok := driver.GoverningPin(pinKey)
	if !ok {
		return nil
	}
	return ExpectedIdentityForPin(pin)
}

func ExpectedIdentityForPin(pin config.DevicePin) *certs.WendyIdentity {
	return enrollflow.ExpectedIdentityForPin(pin)
}

// PinCandidateKeys returns the selected name and discovery-cache alias hints
// for removing redundant saved entries. Names are deduplicated using the pin
// store's normalization. These unauthenticated hints never supply an expected
// identity: clearPinsGoverning removes an alias only when its saved binding
// names the same device as the selected name's own binding.
func (driver *Dialer) PinCandidateKeys(pinKey string) []string {
	return pintarget.Candidates(pinKey, driver.CachedDeviceHostEntry)
}

// LookupPin reads the binding for the selected name. Cloud may authenticate its
// own inventory names, but discovery cannot assert that a different hostname
// is an alias for one of them. Verified enrollment saves additional names as
// explicit bindings instead.
func LookupPin(cfg *config.Config, pinKey string) (config.DevicePin, string, bool) {
	return pintarget.LookupPin(cfg, pinKey)
}

// ErrDeviceIdentityRefused is what every refusal in this package answers
// errors.Is to. It exists so a caller can tell "the device you asked for is not
// what answered" apart from "nothing answered" WITHOUT matching on message
// text: the picker's Bluetooth fallback turns on exactly that distinction, and
// a fallback that silently reaches the rejected device over a second transport
// is the refusal undone.
var ErrDeviceIdentityRefused = errors.New("device identity refused")

// DeviceIdentityRefusalError carries a refusal's full user-facing text while
// staying recognisable to errors.Is. The text is the whole message rather than
// a wrap so the refusals read exactly as they did before this type existed.
type DeviceIdentityRefusalError struct {
	Msg        string
	Diagnostic *PinDiagnostic
	cause      error
	// accept saves the identity the device presented, after the user
	// confirmed it (see acceptChangedIdentity). nil for every other refusal.
	Accept func() error
}

func (e *DeviceIdentityRefusalError) Error() string { return e.Msg }

func (e *DeviceIdentityRefusalError) Unwrap() error { return e.cause }

func (e *DeviceIdentityRefusalError) Is(target error) bool {
	return target == ErrDeviceIdentityRefused
}

// RefuseIdentity builds a refusal that errors.Is(err, errDeviceIdentityRefused)
// recognises. Every refusal raised because the wrong device answered — here and
// in device_pin.go — must go through it.
func RefuseIdentity(format string, args ...any) *DeviceIdentityRefusalError {
	return &DeviceIdentityRefusalError{Msg: fmt.Sprintf(format, args...)}
}

// IdentityRefusal renders a wrong-device rejection. The front doors ask an
// interactive user whether to trust the presented identity, as SSH does for a
// changed host key; without a terminal it stays a refusal.
func IdentityRefusal(pinKey string, im *certs.IdentityMismatchError) error {
	saved, now := IdentityMismatchSides(im)
	var accept func() error
	if im.GotPrincipal != "" || im.GotAsset != "" {
		accept = SaveChangedIdentity(pinKey, ObservedIdentity{MTLS: true, OrgID: int(im.GotOrg), AssetID: im.GotAsset, Principal: im.GotPrincipal})
	}
	return RefuseChangedIdentity(pinKey, fmt.Sprintf("Saved: %s\nNow:   %s", saved, now), accept)
}

// IdentityMismatchSides names the expected and presented identities. A SPIFFE
// principal wins where one is present: the legacy fields cannot tell tenants
// apart, since both sides read as the same asset in org 0.
func IdentityMismatchSides(im *certs.IdentityMismatchError) (saved, now string) {
	saved = fmt.Sprintf("asset %s in organization %s", im.WantAsset, OrgLabel("", im.WantOrg))
	if im.WantPrincipal != "" {
		saved = "principal " + im.WantPrincipal
	}
	switch {
	case im.GotPrincipal != "":
		now = "principal " + im.GotPrincipal
	case im.GotAsset != "":
		now = fmt.Sprintf("asset %s in organization %s", im.GotAsset, OrgLabel("", im.GotOrg))
	default:
		now = "no wendy identity"
	}
	return saved, now
}

// ErrNoAuthenticatedEndpoint is what a "nothing answered" refusal answers
// errors.Is to.
//
// It is deliberately NOT errDeviceIdentityRefused. That sentinel means "the
// device you asked for is not what answered", and the picker's Bluetooth
// fallback turns on exactly that distinction: a fallback that reaches a
// *rejected* device over a second transport is the refusal undone. A device
// that could not be reached over IP at all is the opposite case — it is
// precisely when trying another transport is the right thing to do — so
// filing it under the same sentinel would suppress the fallback for the one
// population that needs it.
var ErrNoAuthenticatedEndpoint = errors.New("no authenticated endpoint answered")

// NoAuthenticatedEndpointError retains the failed target for enrollment's
// explicit trust prompt. Other callers use its diagnostic and errors.Is marker.
type NoAuthenticatedEndpointError struct {
	Msg        string
	PinKey     string
	PinnedKey  string
	Candidates []string
	CertSeen   bool
	// diagnostic is set only when the device answered without TLS — the
	// unprovisioned case. Unwrap exposes it, styled like the identity refusals
	// it then reads as.
	Diagnostic *PinDiagnostic
	// accept forgets the saved identity once the user confirms connecting to
	// the device as unenrolled (see acceptChangedIdentity). Set with diagnostic.
	Accept func() error
}

func (e *NoAuthenticatedEndpointError) Error() string { return e.Msg }

func (e *NoAuthenticatedEndpointError) Is(target error) bool {
	return target == ErrNoAuthenticatedEndpoint
}

// Unwrap yields the styled rendering of an unprovisioned refusal, and nothing
// for the others. The CLI entry point restyles any error in the chain with a
// CLIMessage, splicing it into the surrounding text, so a reachability refusal
// carrying one would lose the plain rendering every other error gets: an
// unstyled wrapper with the error marker mid-line, and no gRPC rewriting.
func (e *NoAuthenticatedEndpointError) Unwrap() error {
	if e.Diagnostic == nil {
		return nil
	}
	return &unprovisionedRefusal{msg: e.Msg, diagnostic: e.Diagnostic}
}

// unprovisionedRefusal is the CLI rendering of a pinned device that answered
// unprovisioned; see noAuthenticatedEndpointError.Unwrap.
type unprovisionedRefusal struct {
	msg        string
	diagnostic *PinDiagnostic
}

func (e *unprovisionedRefusal) Error() string { return e.msg }

// CLIMessage renders the refusal like the identity refusals, whose recovery
// steps it shares.
func (e *unprovisionedRefusal) PinMessage(style *PinStyle) string { return e.diagnostic.Message(style) }

// MissingLoginError is the pinned refusal when this CLI holds no client
// certificate at all (see pinnedRefusalError). No authenticated connection
// could be attempted, so nothing is known about the device: not whether it is
// reachable, and not which identity it would present. The message says only
// that, and that signing in is the next step. The refusal stays in the chain,
// so every caller that branches on it does what it did before.
type MissingLoginError struct {
	Refusal *NoAuthenticatedEndpointError
}

// missingLoginStep matches the step `wendy discover` gives for the same
// situation (missingLANCredentials).
const missingLoginStep = "Run 'wendy auth login' with an account that can access the device's organization, then retry."

func (e MissingLoginError) Error() string {
	device := "this device"
	if e.Refusal.PinnedKey != "" {
		device = fmt.Sprintf("device %q", e.Refusal.PinnedKey)
	}
	return "Not signed in: this CLI has no client certificates, so it could not attempt an authenticated connection to " + device + ".\n" +
		"The saved pin is intact; unpinning the device is not the fix.\n  " + missingLoginStep
}

// NextSteps exposes the sign-in step the message ends with to JSON mode.
func (e MissingLoginError) NextSteps() []string { return []string{missingLoginStep} }

func (e MissingLoginError) Unwrap() error { return e.Refusal }

// OrgOnlyBindingError refuses a device whose saved binding names an
// organization but no device. Older CLIs saved these. No certificate can
// satisfy one, so the device stays refused until the binding is cleared: say
// which one it is and how, rather than only that an identity is required.
type OrgOnlyBindingError struct {
	// key is the name the binding is saved under, which `wendy device unpin`
	// has to be handed to clear it.
	Key string
}

func (e OrgOnlyBindingError) Step() string {
	return "Clear the saved identity, then connect again: wendy device unpin " + ShellQuoteArg(e.Key)
}

func (e OrgOnlyBindingError) Error() string {
	return fmt.Sprintf("The identity this CLI saved for %q names an organization but no device, so it cannot verify the device that answers.\n  ", e.Key) + e.Step()
}

// NextSteps exposes the unpin step the message ends with to JSON mode.
func (e OrgOnlyBindingError) NextSteps() []string { return []string{e.Step()} }

// Is keeps the refusal a missing expected identity: recovery, the Cloud name
// fallback and the unauthenticated-transport guard all stop on that sentinel.
func (e OrgOnlyBindingError) Is(target error) bool { return target == certs.ErrExpectedDeviceIdentity }

// BlocksUnauthenticatedFallback reports whether err forbids reaching this device
// over a transport that enforces nothing — today the picker's Bluetooth
// fallback, where attemptBLEConnect sets no ExpectedIdentity and
// enforceSelectedDevicePin is a no-op.
//
// BOTH refusals block it, for two different reasons, and keeping them distinct
// error types is exactly why this predicate has to exist rather than the gate
// matching one sentinel:
//
//   - errDeviceIdentityRefused: the wrong device answered. Reaching it over a
//     second transport is the refusal undone.
//   - errNoAuthenticatedEndpoint: nothing authenticated answered a host we hold
//     a PIN for — meaning we have reached this device over mTLS before and know
//     it authenticates. An unauthenticated BLE peer advertising its name is not
//     evidence of being that device, so accepting one
//     here would be the downgrade the pin exists to prevent. The error is
//     raised only under target.pinned(), so an unpinned device that simply did
//     not answer still gets its fallback — which is what that fallback is for.
//
// Splitting the sentinels is about what the user is TOLD (an unreachable device
// must not be told its identity is suspect, nor handed an `unpin` command — only
// one that answered without TLS is) and about letting a caller tell the two
// facts apart. It is not licence to route a pinned device onto an
// unauthenticated transport.
func BlocksUnauthenticatedFallback(err error) bool {
	return errors.Is(err, ErrDeviceIdentityRefused) || errors.Is(err, ErrNoAuthenticatedEndpoint) || errors.Is(err, certs.ErrExpectedDeviceIdentity)
}

// PinnedHostNoAuthenticatedEndpointError renders the honest version of what
// used to be a single message shared with genuine identity mismatches: every
// candidate address was dialed and none produced an authenticated endpoint, so
// no certificate ever arrived and no identity was ever compared against the
// pin.
//
// The pin is therefore not evidence of anything here, and this message
// deliberately contains no `wendy device unpin` command. Unpinning is the only
// irreversible action available at this prompt — it discards a trust binding
// that took a successful mTLS connection to establish — and the message that
// used to appear here recommended it for what is usually stale routing. On a
// network that rotates DHCP leases that is a standing invitation to throw the
// binding away on every lease change.
//
// It names every address tried and how many of each family, because "the CLI
// only ever tried one of the several addresses this name resolves to" is the
// fact that made the original report take hours to diagnose.
// certSeen must be true when ANY address rejected our certificate, so the
// message never claims nothing was compared when something was.
//
// One outcome is not about reachability: an address that answered the TLS
// probe in plaintext. That is what an agent reset to unprovisioned looks like —
// plaintext port open, mTLS port closed — after `wendy device unenroll`, a
// reflash or a factory reset (WDY-3974). Calling that "not the fix" sent users
// away from the one command that resolves it, so that case gets the identity
// refusals' guidance instead: unpin if the reset was intentional, otherwise keep
// the pin and verify the device. It is diagnosis only, from evidence the
// authenticated ladder already gathered — nothing is dialled in plaintext to
// produce it, and nothing is unpinned.
func PinnedHostNoAuthenticatedEndpointError(pinKey string, candidates []string, attempts []AttemptError, certSeen bool) *NoAuthenticatedEndpointError {
	failure := &NoAuthenticatedEndpointError{
		PinKey: pinKey, PinnedKey: pinKey,
		Candidates: append([]string(nil), candidates...), CertSeen: certSeen,
	}
	tried := DescribeDialAttempts(attempts)
	if plaintext := addrsAnsweredWithoutTLS(attempts); len(plaintext) > 0 && !certSeen {
		details := fmt.Sprintf("Now:   %s answered without TLS, as an unprovisioned agent does; no mTLS endpoint answered\nTried: %s",
			strings.Join(plaintext, ", "), strings.Join(tried, ", "))
		// The answering address is not proof it is still this device's: a stale
		// DNS or mDNS record can point at a neighbour's freshly flashed board
		// while the device itself is silent. Keep the reachability caution when
		// some address had no agent at all, so an unpin there is a choice made
		// knowing that.
		if silent := hostsWithoutAgent(candidates, plaintext); len(silent) > 0 {
			details += fmt.Sprintf("\nNote:  no agent answered at %s. If %s is no longer this device's address (a stale DNS or mDNS record), the agent answering there is another machine: keep the pin.",
				strings.Join(silent, ", "), strings.Join(hostsOf(plaintext), ", "))
		}
		diagnostic := PinDiagnostic{
			Hostname:   pinKey,
			Heading:    fmt.Sprintf("Connection blocked: device %q is pinned to an enrolled identity but now answers unprovisioned.", pinKey),
			Details:    details,
			Unenrolled: true,
		}
		failure.Msg = diagnostic.Message(nil)
		failure.Diagnostic = &diagnostic
		failure.Accept = ForgetSavedIdentity(pinKey)
		return failure
	}
	var where string
	if len(tried) > 0 {
		where = fmt.Sprintf("at any address it resolves to: %s (each tried on both its plaintext and mTLS port)",
			strings.Join(tried, ", "))
	} else {
		// No mTLS rung ran at all — the CLI holds no usable client certificate
		// for this device. Still not an identity problem, so still no unpin.
		where = fmt.Sprintf("at %s, and no authenticated connection could be attempted (no usable client certificate for this device)",
			strings.Join(candidates, ", "))
	}
	// The diagnosis clause has to stay honest. If some address DID present a
	// certificate we refused, "no identity was compared" would be false, and
	// this message is the one the user acts on.
	diagnosis := "The pin is intact and no device identity was compared, so this is a reachability problem rather than an identity one"
	if certSeen {
		diagnosis = "The pin is intact; one address did present a certificate that was refused, so check the certificate diagnostics above as well as reachability"
	}
	v4, v6 := AddrFamilyCounts(candidates)
	failure.Msg = fmt.Sprintf(
		"device %q is pinned to an enrolled identity and no authenticated endpoint answered %s. "+
			"%s — unpinning the device is not the fix. "+
			"Tried %s; if the device is only reachable over one address family, check that its agent is listening and that stale DNS/mDNS records are not holding the CLI to an address the device no longer has.",
		pinKey, where, diagnosis, DescribeAddrFamilies(v4, v6))
	return failure
}

// notTLSEndpointSignal is how crypto/tls reports a peer that replied in
// something other than TLS. On an agent's plaintext port that is the agent
// itself, serving unprovisioned.
const notTLSEndpointSignal = "first record does not look like a TLS handshake"

// addrsAnsweredWithoutTLS lists, once each and in the order tried, the
// endpoints whose TLS probe was answered in plaintext. Only the ladder's own
// TLS probes are read: the plaintext rung is never offered a pinned host.
func addrsAnsweredWithoutTLS(attempts []AttemptError) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range attempts {
		if a.Err == nil || seen[a.Addr] || !strings.Contains(a.Err.Error(), notTLSEndpointSignal) {
			continue
		}
		seen[a.Addr] = true
		out = append(out, a.Addr)
	}
	return out
}

// hostsWithoutAgent lists, once each and in candidate order, the candidate
// hosts that are not among answered's. In the unprovisioned branch nothing
// presented a certificate, so these are the addresses where no agent answered
// on either port.
func hostsWithoutAgent(candidates, answered []string) []string {
	answeredHost := map[string]bool{}
	for _, host := range hostsOf(answered) {
		answeredHost[host] = true
	}
	var out []string
	for _, host := range hostsOf(candidates) {
		if !answeredHost[host] {
			out = append(out, host)
		}
	}
	return out
}

// hostsOf is the host of each host:port in addrs, once each and in order.
func hostsOf(addrs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, addr := range addrs {
		host := hostOnly(addr)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		out = append(out, host)
	}
	return out
}

// DescribeDialAttempts renders one entry per ADDRESS tried, in the order tried.
// Attempts arrive per address *and port* (the ladder tries the plaintext port
// and the mTLS port), so they are folded by host: six entries for three
// addresses would read as though the CLI had tried twice as many places as it
// did, and the count would then disagree with the family summary the user is
// being asked to act on.
//
// Folding must not merge the ports' outcomes, though. When an address's ports
// failed differently each port is listed with its own last failure; keeping
// only the address's last failure made an unprovisioned device — plaintext
// port answering, mTLS port refusing — read as "connection refused" on both
// (WDY-3974).
func DescribeDialAttempts(attempts []AttemptError) []string {
	type portReason struct{ port, reason string }
	var order []string
	reasons := map[string][]portReason{}
	for _, a := range attempts {
		host := hostOnly(a.Addr)
		if host == "" {
			continue
		}
		if _, seen := reasons[host]; !seen {
			order = append(order, host)
			reasons[host] = nil
		}
		if a.Err == nil {
			continue
		}
		_, port, _ := net.SplitHostPort(a.Addr)
		reason := CondenseDialReason(a.Err.Error())
		found := false
		for i := range reasons[host] {
			if reasons[host][i].port == port {
				reasons[host][i].reason, found = reason, true
			}
		}
		if !found {
			reasons[host] = append(reasons[host], portReason{port: port, reason: reason})
		}
	}
	out := make([]string, 0, len(order))
	for _, host := range order {
		byPort := reasons[host]
		if len(byPort) == 0 {
			out = append(out, host)
			continue
		}
		same := true
		for _, r := range byPort[1:] {
			same = same && r.reason == byPort[0].reason
		}
		if same {
			out = append(out, fmt.Sprintf("%s (%s)", host, byPort[0].reason))
			continue
		}
		parts := make([]string, 0, len(byPort))
		for _, r := range byPort {
			if r.port == "" {
				parts = append(parts, r.reason)
			} else {
				parts = append(parts, fmt.Sprintf("port %s: %s", r.port, r.reason))
			}
		}
		out = append(out, fmt.Sprintf("%s (%s)", host, strings.Join(parts, "; ")))
	}
	return out
}

// CondenseDialReason reduces a gRPC dial error to the one clause that tells the
// user what happened.
//
// The raw text arrives as
// `rpc error: code = Unavailable desc = connection error: desc = "transport:
// Error while dialing: dial tcp 10.0.0.5:50051: connect: connection refused"` —
// the two useful words are at the very END, so truncating the front (which is
// what a plain length cap does) throws away exactly the part being quoted. With
// several addresses to show, that produced a list of identical ellipses.
func CondenseDialReason(reason string) string {
	flat := strings.Join(strings.Fields(reason), " ")
	// Timeouts are rewritten rather than quoted. connectToAgent classifies the
	// error it gets back by SUBSTRING (isReachabilityTimeoutError matches
	// "i/o timeout" / "deadline exceeded" / "connection timed out") to decide
	// whether to print "connection timed out; retrying" and re-run the whole
	// connect. Quoting the transport's own wording inside this message made a
	// black-holed address — the exact case this error exists for — trigger two
	// spurious full re-walks under a misleading banner. The wording below says
	// the same thing to a human and matches none of those classifiers.
	for _, timeout := range []string{"context deadline exceeded", "i/o timeout", "connection timed out"} {
		if strings.Contains(flat, timeout) {
			return "no response before the handshake budget elapsed"
		}
	}
	// Quoted, crypto/tls's wording reads like a certificate problem. What it
	// says is that something answered and does not speak TLS — the opposite of
	// unreachable.
	if strings.Contains(flat, notTLSEndpointSignal) {
		return "answered without TLS"
	}
	// Ordered so a more specific phrase wins over one it contains.
	for _, phrase := range []string{
		"connection refused",
		"no route to host",
		"host is unreachable",
		"network is unreachable",
		"connection reset by peer",
		"no such host",
		"tls: ",
	} {
		if idx := strings.Index(flat, phrase); idx >= 0 {
			return strings.TrimSuffix(strings.TrimSpace(flat[idx:]), `"`)
		}
	}
	const maxReason = 90
	if runes := []rune(flat); len(runes) > maxReason {
		return string(runes[:maxReason]) + "…"
	}
	return flat
}

// hostOnly strips the port from a host:port. Input without a port is returned
// trimmed rather than discarded — a bare host is legitimate here — so the ""
// result this can produce means only "nothing usable was given".
func hostOnly(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimSpace(addr)
	}
	return host
}

// AddrFamilyCounts counts how many of addrs are IPv4 and how many IPv6, folding
// duplicates by host so the same address on two ports counts once.
//
// The fold keeps the zone: fe80::1%en0 and fe80::1%en1 are two candidates, dialed
// over two different interfaces, and either can fail while the other works — so
// the tally has to agree with describeDialAttempts, which lists them separately.
// Only the parse strips the zone, since net.ParseIP rejects a zoned literal.
func AddrFamilyCounts(addrs []string) (v4, v6 int) {
	seen := map[string]bool{}
	for _, addr := range addrs {
		host := hostOnly(addr)
		if host == "" || seen[host] {
			continue
		}
		ip := net.ParseIP(stripZone(host))
		if ip == nil {
			continue
		}
		seen[host] = true
		if ip.To4() != nil {
			v4++
		} else {
			v6++
		}
	}
	return v4, v6
}

// DescribeAddrFamilies renders the family tally as a clause naming both
// families only when both were actually tried — "0 IPv6" invites the reader to
// debug an IPv6 problem that never happened.
func DescribeAddrFamilies(v4, v6 int) string {
	noun := func(n int) string {
		if n == 1 {
			return "address"
		}
		return "addresses"
	}
	switch {
	case v4 > 0 && v6 > 0:
		return fmt.Sprintf("%d IPv4 and %d IPv6 %s", v4, v6, noun(v4+v6))
	case v4 > 0:
		return fmt.Sprintf("%d IPv4 %s", v4, noun(v4))
	case v6 > 0:
		return fmt.Sprintf("%d IPv6 %s", v6, noun(v6))
	default:
		return "no resolved addresses"
	}
}

// SpkiRefusal renders the OTHER pin's rejection: the SPKI store's, which is
// keyed by the certificate's own identity rather than by hostname and fires
// when a device's public key changes while its certificate still names the
// same device. The SPKI store has no hostname in it, so the name comes from
// the dial: pinKey when there is one, the store's own display name otherwise.
// Accepting it forgets the old key, so the next connection records the new one.
func SpkiRefusal(pinKey string, pm *devicepin.PinMismatchError) error {
	named := pinKey
	if named == "" {
		named = pm.DisplayName
	}
	// The certificate named the identity this key is saved for, so the warning
	// is about the key and not about a different identity.
	refusal := RefuseDevicePinRefusal(PinDiagnostic{
		Hostname: named,
		Details:  fmt.Sprintf("Identity: %s\nSaved key: %s\nNow key:   %s", pm.Key, pm.Want, pm.Got),
		Changed:  true, keyChanged: true,
	})
	refusal.Accept = func() error {
		_, err := unpin.RemoveSPKIPinsReporting([]string{pm.Key})
		return err
	}
	refusal.cause = pm
	return refusal
}

// ErrVMChangedDuringConnect is a front door's refusal of a connection whose
// pin key changed while it was being made: a local VM started or stopped
// between the dial and the check, so the check would judge the connection
// under a pin its dial was not made under. Retrying derives the key afresh.
var ErrVMChangedDuringConnect = errors.New("VM state changed during connect")

// RecheckDialPinKey derives the pin key for addr — the address a front door
// dialled, already re-aimed — again after the connection is made, and returns
// errVMChangedDuringConnect, naming both keys, when it no longer equals
// pinKey, the key the dial was made under and the check is about to use. A
// non-loopback address never reads the VM store, so its key cannot change.
func (driver *Dialer) RecheckDialPinKey(addr, pinKey string) error {
	now := driver.PinKeyForAddr(driver.VMForwardDialAddr(addr))
	if now == pinKey {
		return nil
	}
	return fmt.Errorf("%w: %s was dialled as %q but now keys as %q (a local VM started or stopped); retry the command", ErrVMChangedDuringConnect, addr, pinKey, now)
}
