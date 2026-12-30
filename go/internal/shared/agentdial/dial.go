package agentdial

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/resetcleanup"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const DefaultPort = 50051

const MTLSPortOffset = 1

const AgentPlaintextProbeTimeout = 3 * time.Second

// ProbeTimeout bounds a single mTLS connect+probe. The dial target is
// already an IP (resolveAddrOnce), so this only needs to cover TCP + TLS
// handshake; keeping it bounded stops an unreachable/plaintext-only mTLS port
// from stalling the connect before the plaintext fallback.
//
// Provisioned devices authenticate with post-quantum ML-DSA certificates,
// whose handshake is noticeably slower on constrained hardware (Jetson,
// Raspberry Pi) than a classical ECDSA/RSA handshake — ~2.2s observed on a
// quiet device, but under load (CPU contention from an app, concurrent
// connects, etc.) it has been observed exceeding a 3s budget entirely. When
// that happens the probe context is cancelled mid-handshake, the direct
// device-connect path (connectAgentAtAddressWithProvisionedHint) reports it
// as a timeout, and connectToAgent surfaces a misleading "Unauthorized" error
// even though the device accepted the client certificate — it just didn't
// finish in time. 7s gives comfortable headroom above the slowest handshakes
// observed on hardware while still failing a truly-unreachable device in a
// bounded time (see retryOnHandshakeTimeout for the belt-and-braces retry on
// top of this budget).
const ProbeTimeout = 7 * time.Second

// LanAddressProbeBudget bounds a single candidate address in the discover/
// picker version probe (resolveLANAgentVersion). It wraps connectWithAutoTLS,
// whose successful path for a provisioned device costs a TCP+TLS handshake plus
// one mtlsProbeTimeout GetAgentVersion probe (~2.2s observed). A budget shorter
// than mtlsProbeTimeout cancelled the mTLS probe before it could answer, leaving
// provisioned rows — especially USB devices, probed via .local first — stuck on
// the failure glyph even though `wendy device info` (which connects with the
// un-capped root context) succeeded (PR #1297).
//
// connectWithAutoTLSDiagnostics also tries every stored org cert in turn, so a
// user logged into N orgs pays up to N sequential mTLS probes before the cert
// matching the device's org connects. When that cert is not the first one tried
// (e.g. the device is in the user's second org), a fixed single-probe budget
// expires before it is reached — so the picker showed a failure glyph for
// devices in a non-first org while `wendy device info` (uncapped) still worked.
// Scale the budget by the cert count so the outer and inner budgets can't
// silently invert regardless of how many orgs the user is logged into.
func LanAddressProbeBudget(numCerts int) time.Duration {
	if numCerts < 1 {
		numCerts = 1
	}
	return time.Duration(numCerts)*ProbeTimeout + 2*time.Second
}

const ProvisionedAgentMetadataDiscoveryTimeout = 500 * time.Millisecond

const provisionedAgentUnauthorizedStep = "Run 'wendy auth login' with an account that can access this provisioned wendy-agent."

const ProvisionedAgentUnauthorizedMessage = "Unauthorized. " + provisionedAgentUnauthorizedStep

var ErrProvisionedAgentUnauthorized = errors.New(ProvisionedAgentUnauthorizedMessage)

// ErrTLSHandshakeRejected is the sentinel for "the device rejected our client
// certificate during the TLS handshake" — the signature of clock skew (the
// device clock lags the cert's validity window) or a genuine cert mismatch.
// connectWithAutoTLSDiagnostics returns a tlsHandshakeRejectedError, so callers
// can detect this case with errors.Is rather than string matching.
var ErrTLSHandshakeRejected = errors.New("TLS handshake rejected by device")

type TLSHandshakeRejectedError struct {
	Cause         error
	RefreshReason string
	// switchStep, when set, is the advice to follow instead of renewing the
	// current auth context, which would not fix this rejection (WDY-3864).
	SwitchStep string
	// expiredLogin is set when the device's own certificate names a tenant
	// whose stored login has expired by this computer's clock. That, not the
	// device clock, is why it refused the handshake.
	ExpiredLogin *ExpiredLogin
}

func NewTLSHandshakeRejectedError(cause error) error {
	return TLSHandshakeRejectedError{Cause: cause}
}

// Is also reports an expired login as the provisioned agent refusing this
// CLI's credentials: the device is reachable and answered, so neither another
// address, nor the default-device picker, nor a Cloud name lookup can help.
func (e TLSHandshakeRejectedError) Is(target error) bool {
	return target == ErrTLSHandshakeRejected ||
		(target == ErrProvisionedAgentUnauthorized && e.ExpiredLogin != nil)
}

func (e TLSHandshakeRejectedError) Unwrap() error {
	return e.Cause
}

func (e TLSHandshakeRejectedError) Error() string {
	return tlsRecoveryMessage(e)
}

// NextSteps exposes the recovery steps the message ends with to JSON mode.
func (e TLSHandshakeRejectedError) NextSteps() []string {
	return tlsRecoveryNextSteps(e)
}

// OrgMismatchDeviceError reports that the device's server certificate belongs
// to an org the user holds no credentials for — a genuine cross-org mismatch
// distinct from a same-org handshake failure (clock skew / stale cert).
type OrgMismatchDeviceError struct {
	DeviceOrg int32
	UserOrgs  []int32 // distinct orgs the CLI has credentials for
	// userOrgNames is a best-effort org ID -> name map for the user's own orgs,
	// resolved live from the cloud when the error is built. It may be nil or
	// partial (offline, or a name couldn't be fetched); missing entries render as
	// the bare numeric ID. The device's org is deliberately not resolved live —
	// the account has no access to it — so it is named only when this machine's
	// name cache already knows it.
	userOrgNames map[int32]string
}

// formatOrg renders an org as "Name (org N)" when a name was resolved, else the
// bare "org N".
func (e OrgMismatchDeviceError) formatOrg(id int32) string {
	if name := e.userOrgNames[id]; name != "" {
		return fmt.Sprintf("%s (org %d)", name, id)
	}
	return fmt.Sprintf("org %d", id)
}

func (e OrgMismatchDeviceError) Error() string {
	parts := make([]string, len(e.UserOrgs))
	for i, o := range e.UserOrgs {
		parts[i] = e.formatOrg(o)
	}
	have := "none"
	if len(parts) > 0 {
		have = strings.Join(parts, ", ")
	}
	deviceOrg := OrgLabel("", e.DeviceOrg)
	return fmt.Sprintf(
		"The device's certificate indicates it belongs to org %s; your credentials cover %s.\n"+
			"Your account isn't a member of org %s — run 'wendy cloud login' with an account that can access org %s.",
		deviceOrg, have, deviceOrg, deviceOrg)
}

// OrgInCerts reports whether any of the given certs carries the org ID.
func OrgInCerts(org int32, certs []config.CertificateInfo) bool {
	for i := range certs {
		if int32(certs[i].OrganizationID) == org {
			return true
		}
	}
	return false
}

// NewOrgMismatchDeviceError builds an orgMismatchDeviceError, deduplicating the
// user's org IDs (in first-seen order) for the message. orgNames is a best-effort
// ID -> name map for those orgs (may be nil/partial); it only enriches the
// display and never gates the error.
func NewOrgMismatchDeviceError(deviceOrg int32, userCerts []config.CertificateInfo, orgNames map[int32]string) error {
	var userOrgs []int32
	seen := map[int32]bool{}
	for i := range userCerts {
		o := int32(userCerts[i].OrganizationID)
		if o == 0 || seen[o] {
			continue
		}
		seen[o] = true
		userOrgs = append(userOrgs, o)
	}
	return OrgMismatchDeviceError{DeviceOrg: deviceOrg, UserOrgs: userOrgs, userOrgNames: orgNames}
}

// OrgNameResolveTimeout bounds the best-effort ListOrganizations lookup that
// turns numeric org IDs into names in the cross-org mismatch message. The lookup
// runs on an already-failed connection path, so keep it tight and non-fatal.
const OrgNameResolveTimeout = 2 * time.Second

// resolveUserOrgNames returns a best-effort org ID -> name map for the orgs the
// user holds credentials for. Names come from the cloud (ListOrganizations), so
// this needs connectivity; on any error it returns whatever it resolved (possibly
// nil) and the message falls back to the bare numeric ID. Only the user's own
// orgs are resolved — the device's org is one the account has no access to, so
// its name isn't obtainable here.
func resolveUserOrgNames(ctx context.Context, userCerts []config.CertificateInfo) map[int32]string {
	want := map[int32]bool{}
	for i := range userCerts {
		if o := int32(userCerts[i].OrganizationID); o != 0 {
			want[o] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	cfg, err := config.Load()
	if err != nil || len(cfg.Auth) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, OrgNameResolveTimeout)
	defer cancel()

	names := map[int32]string{}
	for i := range cfg.Auth {
		orgs, err := (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).LegacyOrganizations(ctx, &cfg.Auth[i])
		if err != nil {
			continue
		}
		for _, org := range orgs {
			if id := org.GetId(); want[id] && org.GetName() != "" {
				names[id] = org.GetName()
			}
		}
		if len(names) == len(want) {
			break // every org resolved; skip the remaining cloud sessions
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

type OrgMismatchWithCause struct {
	Mismatch error
	Cause    error
}

func (e OrgMismatchWithCause) Error() string {
	return e.Mismatch.Error()
}

func (e OrgMismatchWithCause) Unwrap() []error {
	if e.Cause == nil {
		return []error{e.Mismatch}
	}
	return []error{e.Mismatch, e.Cause}
}

// ChooseRejectionError picks the error for an mTLS cert-rejection outcome. A
// genuine cross-org mismatch (the device's observed org is set and is not one
// the user holds a cert for) gets the actionable orgMismatchDeviceError; every
// other case (same-org failure such as clock skew, or no org observed) falls
// through to errTLSHandshakeRejected, whose downstream handling offers the
// clock-skew and refresh-certs remedies.
func (driver *Dialer) ChooseRejectionError(ctx context.Context, observedDeviceOrg int32, allCerts []config.CertificateInfo, cause error) error {
	return driver.ChooseRejectionErrorForScope(ctx, certs.Scope{OrgID: observedDeviceOrg}, allCerts, cause)
}

// ChooseRejectionErrorForScope is chooseRejectionError for a device whose
// certificate may name a pki-core tenant rather than a numeric org. Such a
// device has org 0, and an org-0 diagnosis weighs every stored login: one
// unexpired login for any other tenant hid the device tenant's expired one, and
// the rejection was then reported as a possible device clock error. A login
// that has expired is checked first, for that tenant only, and is never
// treated as a clock problem.
func (driver *Dialer) ChooseRejectionErrorForScope(ctx context.Context, device certs.Scope, allCerts []config.CertificateInfo, cause error) error {
	observedDeviceOrg := device.OrgID
	if observedDeviceOrg != 0 && !OrgInCerts(observedDeviceOrg, allCerts) {
		return OrgMismatchWithCause{
			Mismatch: NewOrgMismatchDeviceError(observedDeviceOrg, allCerts, driver.ResolveOrganizations(ctx, allCerts)),
			Cause:    cause,
		}
	}
	now := time.Now()
	if device.TenantUUID != "" {
		if login := ExpiredLoginForTenant(device.TenantUUID, allCerts, now); login != nil {
			return TLSHandshakeRejectedError{Cause: cause, ExpiredLogin: login}
		}
	}
	rejection := TLSHandshakeRejectedError{Cause: cause, SwitchStep: SwitchContextStep(observedDeviceOrg)}
	if IsTLSCertificateError(cause) {
		rejection.RefreshReason = expiredClientCertificateReason(observedDeviceOrg, allCerts, now)
	}
	return rejection
}

// firstContactRefusal reports an enrolled device that refused this CLI's
// certificate when no saved identity was involved. Only the device's own
// answer (a TLS alert or an Unauthenticated status) is reworded; an expired
// login, a cross-org device, or a failure of the CLI's own checks keeps its
// specific message. errors.Is still sees the underlying rejection.
func firstContactRefusal(name string, rejection error, attempts []AttemptError) error {
	var plain TLSHandshakeRejectedError
	if !errors.As(rejection, &plain) || ExpiredLoginFrom(rejection) != nil || IsCertRefreshableError(rejection) {
		return rejection
	}
	for _, attempt := range attempts {
		if strings.Contains(attempt.Err.Error(), "remote error: tls:") || status.Code(attempt.Err) == codes.Unauthenticated {
			return deviceRefusedUserError{name: name, cause: rejection}
		}
	}
	return rejection
}

// deviceRefusedUserError is an enrolled device saying no to this user.
type deviceRefusedUserError struct {
	name  string
	cause error
}

const DeviceRefusedUserStep = "Sign in with an account that has access to this device ('wendy auth login'), then retry."

func (e deviceRefusedUserError) Error() string {
	name := e.name
	if name == "" {
		name = "The device"
	} else {
		name = fmt.Sprintf("Device %q", name)
	}
	return name + " is enrolled and refused your sign-in certificate.\n  " + DeviceRefusedUserStep
}

func (e deviceRefusedUserError) NextSteps() []string { return []string{DeviceRefusedUserStep} }

func (e deviceRefusedUserError) Unwrap() error { return e.cause }

type provisionedAgentUnauthorizedError struct {
	cause error
}

// NewProvisionedAgentUnauthorizedError reports a provisioned agent that did
// not accept the CLI's credentials. It matches errProvisionedAgentUnauthorized
// with errors.Is; without a cause its message is exactly that sentinel's.
func NewProvisionedAgentUnauthorizedError(cause error) error {
	return provisionedAgentUnauthorizedError{cause: cause}
}

func (e provisionedAgentUnauthorizedError) Error() string {
	if e.cause == nil {
		return ProvisionedAgentUnauthorizedMessage
	}
	if IsClockSkewSuspectError(e.cause) {
		return tlsRecoveryMessage(e.cause)
	}
	if IsReachabilityTimeoutError(e.cause) {
		return "The device's secure endpoint did not respond before the connection deadline.\n  " + strings.Join(e.NextSteps(), "\n  ")
	}
	return fmt.Sprintf("Could not connect to the device's advertised secure endpoint.\n  For connection details rerun with WENDY_TLS_DEBUG=1.\nLast mTLS error: %s", terminaloutput.StripControl(e.cause.Error()))
}

// NextSteps exposes the same evidence-based advice as the text message.
func (e provisionedAgentUnauthorizedError) NextSteps() []string {
	switch {
	case e.cause == nil:
		return []string{provisionedAgentUnauthorizedStep}
	case IsClockSkewSuspectError(e.cause):
		return tlsRecoveryNextSteps(e.cause)
	case IsReachabilityTimeoutError(e.cause):
		return []string{"Check its network connection and retry.", "For connection details rerun with WENDY_TLS_DEBUG=1."}
	}
	return []string{"For connection details rerun with WENDY_TLS_DEBUG=1."}
}

// AgentNotListeningError reports that the mTLS port refused the TCP connection:
// the host answered, but no wendy-agent was bound to the port.
//
// This is deliberately NOT a provisionedAgentUnauthorizedError. The two arrive
// at the same place — every mTLS rung failed, the plaintext probe failed, and
// mDNS still advertises an mTLS agent — but a refused connection carries no
// authentication verdict at all: the agent never got far enough to look at our
// certificate. Reporting it as "Unauthorized. Run 'wendy auth login'" sends the
// user to re-authenticate credentials that were never in question, and the most
// common way to hit it is the few-second window after `wendy device update`
// restarts the very agent we are dialling.
type AgentNotListeningError struct {
	Addr  string // mTLS address that refused, "" when the cause did not name one
	Cause error
}

func (e AgentNotListeningError) Error() string {
	where := "the device's mTLS port"
	if e.Addr != "" {
		where = e.Addr
	}
	// Deliberately free of the raw "rpc error: code = ..." text. formatError in
	// cmd/wendy rewrites everything from that marker onwards into "Could not
	// connect to device. Is it powered on and connected to the network?", which
	// contradicts this diagnosis — the device answered, its agent just isn't
	// bound. The cause stays reachable through Unwrap for callers and for
	// WENDY_TLS_DEBUG=1, which already logs every rung verbatim.
	return fmt.Sprintf(
		"No wendy-agent is listening on %s (connection refused).\n"+
			"The device advertises an mTLS agent, so this is not an authentication problem — the agent is most likely restarting, which is expected for a few seconds after 'wendy device update'. Retry shortly.\n"+
			"If it persists, check the device's power and network connection. If it is online through Wendy Cloud, inspect the agent there.\n"+
			"For full TLS details rerun with WENDY_TLS_DEBUG=1",
		where)
}

func (e AgentNotListeningError) Unwrap() error { return e.Cause }

// IsConnectionRefusedError reports whether an mTLS failure is a refused TCP
// connection. Matched on the message rather than errors.Is(syscall.ECONNREFUSED)
// because gRPC flattens the dial error into a status description long before it
// reaches us, which is also why every sibling predicate here
// (isTLSCertificateError, isReachabilityTimeoutError) matches on text.
func IsConnectionRefusedError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection refused")
}

// ProvisionedAgentConnectError preserves the secure endpoint failure. A nil
// mTLS error means no client credentials were available; transport failures do
// not establish that logging in or refreshing certificates would help.
func ProvisionedAgentConnectError(mtlsErr error) error {
	if IsConnectionRefusedError(mtlsErr) {
		var attempt AttemptError
		addr := ""
		if errors.As(mtlsErr, &attempt) {
			addr = attempt.Addr
		}
		return AgentNotListeningError{Addr: addr, Cause: mtlsErr}
	}
	return NewProvisionedAgentUnauthorizedError(mtlsErr)
}

// IsReachabilityTimeoutError follows causes so recovery messages cannot hide
// a timeout or turn a separate broadcast failure into a connection timeout.
func IsReachabilityTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range wrapped.Unwrap() {
			if IsReachabilityTimeoutError(cause) {
				return true
			}
		}
		return false
	}
	if cause := errors.Unwrap(err); cause != nil {
		return IsReachabilityTimeoutError(cause)
	}
	msg := err.Error()
	return strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "connection timed out") ||
		strings.Contains(msg, "deadline exceeded")
}

// IsTLSCertificateError identifies certificate failures, including ambiguous
// peer alerts. It does not establish that refreshing client credentials helps.
func IsTLSCertificateError(err error) bool {
	if err == nil {
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range wrapped.Unwrap() {
			if IsTLSCertificateError(cause) {
				return true
			}
		}
		return false
	} else if wrapped := errors.Unwrap(err); wrapped != nil {
		return IsTLSCertificateError(wrapped)
	}
	msg := err.Error()
	if strings.Contains(msg, "first record does not look like a TLS handshake") {
		return false
	}
	for _, signal := range []string{
		// Server verification can fail before the peer evaluates our client
		// certificate, especially when we only tried another org's credential.
		"x509:",
		"server certificate belongs to org ",
		"certificate is not valid for client authentication",
		"certificate not valid at current time",
		"certificate has expired",
		"expired certificate",
		"remote error: tls: bad certificate",
		"remote error: tls: certificate required",
	} {
		if strings.Contains(msg, signal) {
			return true
		}
	}
	return false
}

// IsExplicitTLSRejection distinguishes certificate errors and peer TLS alerts
// from inferred handshake failures such as a timeout.
func IsExplicitTLSRejection(err error) bool {
	return err != nil && (strings.Contains(strings.ToLower(err.Error()), "remote error: tls:") || IsCertRefreshableError(err))
}

func (e provisionedAgentUnauthorizedError) Is(target error) bool {
	return target == ErrProvisionedAgentUnauthorized
}

func (e provisionedAgentUnauthorizedError) Unwrap() error {
	return e.cause
}

// HostPort formats a host and port into an address string,
// wrapping IPv6 addresses in brackets as required by RFC 3986.
// Uses netip.ParseAddr so IPv6 link-local addresses with zone IDs
// (e.g. fe80::1%en0) are correctly detected and bracketed.
func HostPort(host string, port int) string {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Is6() {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// MDNSBrowseTimeout bounds the mDNS fallback browse so an offline device
// does not stall a command for the full default discovery window.
const MDNSBrowseTimeout = 4 * time.Second

// MDNSBrowseTimeoutValue returns the mDNS fallback browse timeout, allowing
// WENDY_MDNS_TIMEOUT (a Go duration like "8s") to raise it for slow networks
// where the default window is too short to hear a response. Values outside
// [1s, 30s] are ignored in favour of the default.
func MDNSBrowseTimeoutValue() time.Duration {
	if v := os.Getenv("WENDY_MDNS_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Second && d <= 30*time.Second {
			return d
		}
	}
	return MDNSBrowseTimeout
}

// ResolveHostMDNSFallback resolves a bare hostname to a single IP, preferring
// IPv4. It tries the OS resolver first, then falls back to an mDNS browse for
// ".local" names. The OS resolver (and thus gRPC's) can't see mDNS ".local"
// names on Windows or on Linux hosts without nss-mdns/avahi — and the shipped
// binaries are built CGO_ENABLED=0, so they use Go's pure resolver which
// ignores nss-mdns entirely. Only macOS resolves ".local" natively. The
// mDNS-browse fallback keeps ".local" names working on those platforms (issue
// #1155). A bare IP literal is returned unchanged; "" is returned when the
// name cannot be resolved and no advertised mDNS device matches.
//
// This is the single-address form, kept for the callers that genuinely want one
// address (localIPForHost, resolveHostPreferRoutable). Anything that DIALS the
// result wants resolveHostAllMDNSFallback: taking the first address and
// discarding the rest is what let one stale record make a reachable device look
// unreachable.
func (driver *Dialer) ResolveHostMDNSFallback(ctx context.Context, host string) string {
	if all := driver.ResolveHostAllMDNSFallback(ctx, host); len(all) > 0 {
		return all[0]
	}
	return ""
}

// MaxDialCandidates bounds the address list and concurrent connection attempts.
// Three covers a device holding one IPv4 plus a couple of IPv6 addresses without
// letting stale DNS records create arbitrary connection fan-out.
//
// Direct endpoints that do not accept TCP cost one bounded dial per port,
// independent of certificate count. Responsive endpoints and proxy routes
// retain the per-certificate mtlsProbeTimeout budget.
// Commands such as enroll and info have no overall connection deadline, so this
// cap matters even though discovery callers supply their own deadlines. The
// cached path can run the walk twice when fresh resolution finds new addresses.
const MaxDialCandidates = 3

// stripZone removes an IPv6 zone suffix ("fe80::1%en0" → "fe80::1") so
// net.ParseIP, which rejects zones, can be used on an address that may carry
// one. USB link-local addresses reach this code routinely.
func stripZone(host string) string {
	if i := strings.IndexByte(host, '%'); i >= 0 {
		return host[:i]
	}
	return host
}

// OrderDialCandidates de-duplicates ips and orders them by how likely a dial to
// each is to reach a device on an ordinary LAN: IPv4 first, then routable IPv6,
// then link-local and ULA IPv6 last. Connect paths add host-interface preference
// with orderRoutedDialCandidates below.
//
// The ordering is a preference *within an exhaustive walk*, not a filter. The
// single-address resolvers this replaced also preferred IPv4, but they THREW
// THE REST AWAY, which is what let one stale record make a reachable device
// look unreachable. Anything unparseable is dropped rather than passed through:
// a non-address in this list can only produce a dial that cannot succeed.
func OrderDialCandidates(ips []string) []string {
	ordered := orderDialCandidatesUnbounded(ips)
	if len(ordered) > MaxDialCandidates {
		ordered = ordered[:MaxDialCandidates]
	}
	return ordered
}

func orderDialCandidatesUnbounded(ips []string) []string {
	var v4, v6Global, v6Local []string
	seen := map[string]bool{}
	for _, raw := range ips {
		ip := strings.TrimSpace(raw)
		if ip == "" || seen[ip] {
			continue
		}
		parsed := net.ParseIP(stripZone(ip))
		if parsed == nil {
			continue
		}
		seen[ip] = true
		switch {
		case parsed.To4() != nil:
			v4 = append(v4, ip)
		case parsed.IsLinkLocalUnicast() || parsed.IsPrivate():
			v6Local = append(v6Local, ip)
		default:
			v6Global = append(v6Global, ip)
		}
	}
	ordered := make([]string, 0, len(v4)+len(v6Global)+len(v6Local))
	ordered = append(ordered, v4...)
	ordered = append(ordered, v6Global...)
	ordered = append(ordered, v6Local...)
	return ordered
}

// OrderRoutedDialCandidates adds host-interface preference, then the device's
// own cable addresses (deviceWired), to the ordinary address-family ordering.
// It runs before the candidate cap so a wired answer cannot be dropped merely
// because several Wi-Fi/IPv6 records arrived first.
func (driver *Dialer) OrderRoutedDialCandidates(ips, deviceWired []string) []string {
	ordered := driver.preferWiredDialCandidates(orderDialCandidatesUnbounded(ips), deviceWired)
	if len(ordered) > MaxDialCandidates {
		ordered = ordered[:MaxDialCandidates]
	}
	return ordered
}

// ResolveHostAllMDNSFallback resolves a bare hostname to EVERY address it
// answers to, ordered by orderDialCandidates. It is the list-returning form of
// resolveHostMDNSFallback and the same fallback chain: OS resolver first, then
// an mDNS browse for ".local" names (see resolveHostMDNSFallback's doc for why
// the browse is needed at all). A bare IP literal comes back as itself; an
// empty slice means the name could not be resolved.
func (driver *Dialer) ResolveHostAllMDNSFallback(ctx context.Context, host string) []string {
	if net.ParseIP(stripZone(host)) != nil {
		return []string{host}
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	ips, err := driver.LookupHost(rctx, host)
	cancel()
	if err != nil {
		ips = nil
	}

	// A .local hostname can legitimately answer once per interface. When the
	// discovery cache tells us its saved path is Wi-Fi or internally inconsistent
	// (for example en7 metadata with an en0-routed IP), merge interface-scoped
	// DNS-SD sightings even though the system resolver returned an answer. Once a
	// correct wired address is cached, the last-known-good path avoids this browse.
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	isLocal := strings.HasSuffix(normalized, ".local")
	needsInterfaceBrowse := len(orderDialCandidatesUnbounded(ips)) == 0
	var wired []string
	if isLocal {
		if cached, ok := driver.CachedDeviceHostEntry(host); ok {
			wired = cached.WiredAddresses
			if !needsInterfaceBrowse {
				needsInterfaceBrowse = !driver.ShouldUseCachedDeviceAddress(cached.InterfaceName, cached.IP)
			}
		}
	}
	if needsInterfaceBrowse && isLocal {
		browsed, browsedWired := driver.resolveMDNSHostAll(ctx, host)
		ips = append(ips, browsed...)
		wired = append(wired, browsedWired...)
	}
	// One host link hearing a device's cable and Wi-Fi often caches just one
	// of them; the cable joins once it answers for itself.
	ips = append(ips, driver.AnsweringCables(ctx, host, wired, ips)...)
	return driver.OrderRoutedDialCandidates(ips, wired)
}

// ResolveAddrOnce resolves a host:port whose host is a DNS/mDNS name to an
// preferred IP:port, so the dials below target a literal IP. A wired host route
// outranks Wi-Fi; within equal/unknown transports IPv4 keeps its usual lead.
// gRPC
// otherwise resolves the name separately for every ClientConn we open (mTLS
// port, mTLS port+1, plaintext), and an mDNS ".local" name that resolves to
// both IPv6 and IPv4 can cost a multi-second IPv6 connect timeout per dial on
// networks without IPv6 routing. Preferring IPv4 and resolving once removes
// both costs. On any resolution failure it returns addr unchanged so gRPC's
// own resolver remains the fallback.
func (driver *Dialer) ResolveAddrOnce(ctx context.Context, addr string) string {
	return driver.ResolveAddrCandidates(ctx, addr)[0]
}

// ResolveAddrCandidates is resolveAddrOnce's list-returning form: every address
// the host answers to, each joined back to port, in routed-candidate order.
// It never returns an empty slice — on any resolution failure the sole element
// is addr unchanged, so gRPC's own resolver remains the last fallback exactly as
// before.
func (driver *Dialer) ResolveAddrCandidates(ctx context.Context, addr string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return []string{addr} // not host:port
	}
	if net.ParseIP(stripZone(host)) != nil {
		return []string{addr} // already a literal IP (possibly zoned, e.g. USB link-local)
	}
	ips := driver.ResolveHostAllMDNSFallback(ctx, host)
	if len(ips) == 0 {
		return []string{addr}
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.JoinHostPort(ip, port))
	}
	return out
}

// ResolveMDNSHost browses the LAN via mDNS and returns the IP address advertised
// by a device whose hostname matches host. It is the fallback used when the OS
// resolver cannot resolve an mDNS ".local" name — mirroring the discover/picker
// path, which already prefers discovered IPs for the same reason. Returns "" for
// non-".local" hosts or when no advertised device matches.
func (driver *Dialer) ResolveMDNSHost(ctx context.Context, host string) string {
	if all, _ := driver.resolveMDNSHostAll(ctx, host); len(all) > 0 {
		return all[0]
	}
	return ""
}

// resolveMDNSHostAll is resolveMDNSHost's list-returning form: the IPs of every
// advertised device whose hostname matches host, in browse order, and the cable
// addresses those devices advertise.
//
// The browse is the ONLY way the shipped CLI resolves a ".local" name (built
// CGO_ENABLED=0, so the pure Go resolver never consults mDNS), which made this
// the path that mattered most and the one with no address preference at all: it
// returned whichever matching record the browse happened to surface first.
// Returning the full list lets the caller order and walk them.
func (driver *Dialer) resolveMDNSHostAll(ctx context.Context, host string) (ips, wired []string) {
	// A dial made *by* a discovery probe must never browse: the browse starts
	// another discovery session, whose probes dial, which browse again. Each
	// level re-reads and re-parses the CLI config, certs and pin store, so the
	// tree cost 934 MB of live heap (83% of the process) in one long-running
	// `wendy device logs`. The probe already has the addresses this browse would
	// look up — discovery handed them to it. See discovery.WithinProbe.
	if discovery.IsWithinProbe(ctx) {
		return nil, nil
	}
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !strings.HasSuffix(normalized, ".local") {
		return nil, nil
	}
	timeout := MDNSBrowseTimeoutValue()
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	devices, err := driver.BrowseLAN(bctx, timeout)
	if err != nil {
		return nil, nil
	}
	want := NormalizeMDNSHost(host)
	for _, dev := range devices {
		if dev.IPAddress == "" {
			continue
		}
		if NormalizeMDNSHost(dev.Hostname) == want {
			ips = append(ips, dev.IPAddress)
			wired = append(wired, dev.WiredAddresses...)
		}
	}
	return ips, wired
}

// NormalizeMDNSHost lowercases a hostname and strips a trailing dot and ".local"
// suffix so "Wendy-Thor.local." and "wendy-thor" compare equal.
func NormalizeMDNSHost(host string) string {
	return pintarget.NormalizeMDNSHost(host)
}

// CachedDeviceEntry returns the device-cache entry, if any, whose Hostname
// matches host (normalizeMDNSHost equality), regardless of the entry's age
// — the connect fast path deliberately uses stale entries too (a stale IP
// costs one bounded dial attempt; the stale-cache retry re-resolves). When
// several entries' hostnames normalize equal (e.g. a device re-provisioned
// under a new identity), the most recent LastSeen wins. Shared by
// cachedDeviceHostEntry's lookup and cacheConnectSuccess's write path so a
// connect-success write always lands under a real device's existing
// identity.
func CachedDeviceEntry(cache *discoverycache.Cache, host string) (discoverycache.Entry, bool) {
	return pintarget.CachedEntry(cache, host)
}

// CachedDeviceHostEntry loads the device cache and returns the entry whose
// hostname matches host (any age, most recent wins). This is the device-cache
// fast path's lookup: a hit here lets connectWithAutoTLSDiagnostics skip
// resolveAddrOnce (and the OS-resolver/mDNS-browse work it can do) entirely.
// Returns the empty entry and false when the cache is unavailable or nothing
// matches.
func (driver *Dialer) CachedDeviceHostEntry(host string) (discoverycache.Entry, bool) {
	return pintarget.CachedHost(host, driver.LoadCache)
}

// LkgTCPConnectTimeout bounds the last-known-good fast path's TCP
// pre-check. A dead or reassigned cached IP must cost at most this before
// the connect falls through to fresh resolution — without the bound, the
// full ladder would burn its mtlsProbeTimeout budgets against a black hole.
const LkgTCPConnectTimeout = 1 * time.Second

// LkgTCPAlive reports whether addr answers a bounded TCP connect within
// lkgTCPConnectTimeout. It's the shared dead-IP bound: dialAgentLKG uses it
// against the cached mTLS endpoint, and connectWithAutoTLSDiagnostics uses it
// directly against the cached plaintext endpoint for LKG-ineligible entries
// (MTLS=false or Port==0), which never call dialAgentLKG at all.
func (driver *Dialer) LkgTCPAlive(addr string) bool {
	raw, err := driver.TCPDial("tcp", addr, LkgTCPConnectTimeout)
	if err != nil {
		return false
	}
	raw.Close()
	return true
}

var errReadProfile = errors.New("unable to open Wendy profile")

// LKGOutcome distinguishes the cached dial outcomes so its
// caller can tell a dead cached IP (never worth retrying against — fresh
// resolution is strictly better) apart from a live host that simply failed
// its handshake (worth the existing cached-IP ladder + stale-retry
// diagnostics, because the host is proven reachable).
type LKGOutcome int

const (
	// lkgConnected: the direct dial succeeded; conn is ready to use.
	LkgConnected LKGOutcome = iota
	// lkgDeadTCP: the TCP pre-check itself failed — the cached IP is dead
	// or unreachable. The caller must not run the cached-IP ladder against
	// it; fresh resolution is the only useful next step.
	LkgDeadTCP
	// lkgHandshakeFailed: TCP answered but the mTLS ladder didn't produce a
	// usable mTLS connection (ladder error, nil conn, or a plaintext
	// downgrade). The host is alive, so the ordinary cached-IP ladder and
	// its diagnostics still have value.
	LkgHandshakeFailed
	// A profile failure cannot be recovered by resolving a different address.
	LkgProfileFailed
)

// dialCached is the last-known-good direct dial: one bounded attempt at a
// cached device's advertised mTLS endpoint with the entry's org's cert
// first. The returned lkgOutcome tells the caller how to fall through —
// dialCached never surfaces its own failures as the connect's outcome.
// Trust is unchanged: the same certs, verifiers, and pins run here as on
// the ordinary path; the cache contributes routing only — pinKey is the name
// the caller was asked for, NOT the entry's IP or display name, so a poisoned
// cache row cannot pick which identity this dial is allowed to accept.
func (driver *Dialer) dialCached(ctx context.Context, e discoverycache.Entry, pinKey string) (*grpcclient.AgentConnection, error, LKGOutcome) {
	addr := HostPort(e.IP, e.Port)
	tlsDebug := os.Getenv("WENDY_TLS_DEBUG") != ""
	if !driver.LkgTCPAlive(addr) {
		if tlsDebug {
			fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] lkg %s: tcp pre-check failed\n", addr)
		}
		return nil, nil, LkgDeadTCP
	}
	stored, err := driver.StoredCertificates()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReadProfile, err), LkgProfileFailed
	}
	certs := RotateCertsForOrg(stored, e.OrgID)
	if len(certs) == 0 {
		// TCP answered, so the host is alive — this just means there's
		// nothing to dial with. Route through the ordinary path rather than
		// treating it like a dead IP.
		return nil, nil, LkgHandshakeFailed
	}
	target := driver.NewTarget(pinKey, addr)
	if target.Err() != nil {
		return nil, target.Err(), LkgProfileFailed
	}
	conn, mtlsErr, err := driver.DialWithCerts(ctx, target, certs)
	if err != nil || conn == nil || !conn.IsMTLS {
		// The entry advertised mTLS; a plaintext downgrade here would be
		// surprising, so route it through the ordinary path instead.
		// Describe the reason before closing conn — two of the three cases
		// carry no err at all, and reading conn.IsMTLS after Close would be
		// reading a torn-down connection.
		reason := lkgDialFailureReason(conn, mtlsErr, err)
		if conn != nil {
			conn.Close()
		}
		if tlsDebug {
			fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] lkg %s: direct dial failed: %s\n", addr, reason)
		}
		return nil, mtlsErr, LkgHandshakeFailed
	}
	if tlsDebug {
		fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] lkg %s: connected\n", addr)
	}
	return conn, mtlsErr, LkgConnected
}

// lkgDialFailureReason describes, for WENDY_TLS_DEBUG output, why the LKG
// ladder attempt didn't yield a usable mTLS connection. Only one of the three
// failure modes actually carries a ladder error: a nil conn and a plaintext
// downgrade both come back with err == nil, so formatting err alone printed a
// bare "<nil>" for exactly the two cases whose cause is least obvious. The
// downgrade case reports mtlsErr — the mTLS-probe diagnostic explaining why
// the ladder fell back to plaintext — since that, not the (absent) ladder
// error, is the reason the entry's advertised mTLS endpoint wasn't usable.
func lkgDialFailureReason(conn *grpcclient.AgentConnection, mtlsErr, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case conn == nil:
		return "ladder returned no connection"
	case mtlsErr != nil:
		return fmt.Sprintf("ladder downgraded to plaintext though the cache entry advertised mTLS: %v", mtlsErr)
	default:
		return "ladder downgraded to plaintext though the cache entry advertised mTLS"
	}
}

// IsMDNSShapedHost reports whether host is a plausible mDNS device name: a
// bare hostname (no dot) other than the reserved loopback name "localhost",
// or one already carrying the ".local" suffix. Real FQDNs and tunnel/relay
// hostnames (dotted, non-".local") are excluded — those are never advertised
// over mDNS, so minting a fabricated device-cache identity for them would be
// actively wrong rather than merely useless. "localhost" is excluded
// separately since it's never a real device; without this a dev pointed at a
// local agent by that name would get a nonsense "localhost.local" entry.
func IsMDNSShapedHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return false
	}
	if strings.HasSuffix(h, ".local") {
		return true
	}
	return !strings.Contains(h, ".")
}

// MDNSLocalHint returns guidance for ".local" mDNS resolution failures. The
// shipped CLI is built CGO_ENABLED=0, so it can't see ".local" names via the OS
// resolver (nss-mdns) and relies on an mDNS browse (avahi/raw multicast)
// instead; that browse needs multicast on the path. Returns "" for
// non-".local" hosts.
func MDNSLocalHint(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !strings.HasSuffix(h, ".local") {
		return ""
	}
	return "\n  Resolving a .local name needs mDNS: ensure avahi-daemon is running and" +
		" UDP 5353 isn't firewalled (e.g. 'sudo ufw allow 5353/udp'), or connect by IP."
}

// Connect resolves plaintextAddr and runs the mTLS/
// plaintext dial ladder (see dialAgentLadder) against it. A DNS/mDNS-name host
// with a device-cache entry (any age; see cachedDeviceEntry) normally skips
// resolution and dials the cached IP directly — the "instant connect" fast
// path. A row positively observed on Wi-Fi is re-resolved so a simultaneous
// Ethernet answer can win; legacy/unknown and wired rows stay instant. The
// cached IP can be stale (the device moved, rebooted onto a new
// DHCP lease, etc.), so this distinguishes a dead cached IP from a live one
// that simply failed its handshake:
//
//   - A dead cached IP (dialAgentLKG's TCP pre-check fails, or — for entries
//     ineligible for the LKG direct dial — lkgTCPAlive's own pre-check
//     fails) never enters the cached-IP ladder at all: fromCache stays
//     false and the flow below falls straight through to fresh resolution,
//     bounding the dead-IP worst case at ~lkgTCPConnectTimeout instead of a
//     full ladder against a black hole.
//   - A live cached IP that fails its handshake (lkgHandshakeFailed, or an
//     LKG-ineligible entry that passed its TCP pre-check) is never treated
//     as "device unreachable" (spec §4) on that basis alone: it runs the
//     cached-IP ladder, and if that doesn't answer, re-resolves exactly as
//     the cache-miss path would and retries the whole ladder once — for ANY
//     failure, including a completed-but-rejected handshake. A cached address
//     is a hint, never a fact: on a network that rotates DHCP leases it can be
//     held by a different device that answers and legitimately fails the
//     check, so "something answered here" is not evidence that the right
//     something is still here. The retry is skipped only when re-resolution
//     yields the very addresses just tried (no new information, and the case
//     that preserves a proven diagnostic) or when ctx has no budget left.
//
// The device-cache write for a confirmed-live connection does NOT happen
// here — a lazy plaintext "success" from this function proves nothing (see
// cacheFastPathReachable's doc); it happens at
// connectAgentAtAddressWithProvisionedHint's real post-connect proof of life.
func (driver *Dialer) Connect(ctx context.Context, plaintextAddr string, extraCandidates ...string) (*grpcclient.AgentConnection, error, error) {
	return driver.ConnectKeyed(ctx, plaintextAddr, "", extraCandidates...)
}

// ConnectKeyed is connectWithAutoTLSDiagnostics for a
// front door that has already derived the pin key it will judge the
// connection under (connectToAgent and resolveTarget). A non-empty pinKey is
// dialled under as given, at plaintextAddr as given: the caller re-aimed the
// address when it derived the key, and deriving either again here could
// disagree with the caller's own check once a local VM starts or stops
// mid-connect — the ladder's Expected identity and plaintext block would come
// from one pin and the post-connect check from another. "" derives both here,
// as connectWithAutoTLSDiagnostics always has.
func (driver *Dialer) ConnectKeyed(ctx context.Context, plaintextAddr, pinKey string, extraCandidates ...string) (*grpcclient.AgentConnection, error, error) {
	if pinKey == "" {
		plaintextAddr = driver.VMForwardDialAddr(plaintextAddr)
		pinKey = driver.PinKeyForAddr(plaintextAddr)
	}
	conn, mtlsErr, err := driver.connectWithAutoTLSDiagnosticsTarget(ctx, plaintextAddr, pinKey, extraCandidates...)
	if conn != nil {
		conn.DevicePinKey = pinKey
	}
	return conn, mtlsErr, err
}

func (driver *Dialer) connectWithAutoTLSDiagnosticsTarget(ctx context.Context, plaintextAddr, pinKey string, extraCandidates ...string) (*grpcclient.AgentConnection, error, error) {
	// An admin-entitled on-device container reaches the agent over its local
	// unix socket (bind-mounted by the `admin` entitlement) with no mTLS. When
	// WENDY_AGENT_SOCKET is set, route every command through it and skip all
	// discovery/mTLS logic. Empty/unset => unchanged off-device behavior.
	if sock := os.Getenv("WENDY_AGENT_SOCKET"); sock != "" {
		conn, err := grpcclient.ConnectUnix(ctx, sock)
		return conn, nil, err
	}

	tlsDebug := os.Getenv("WENDY_TLS_DEBUG") != ""
	originalAddr := plaintextAddr
	// Every rung below dials with this same key, so which device is
	// acceptable never depends on what discovery answered.
	fromCache := false
	if plainHost, plainPort, splitErr := net.SplitHostPort(plaintextAddr); splitErr == nil && net.ParseIP(plainHost) == nil {
		if e, ok := driver.CachedDeviceHostEntry(plainHost); ok && driver.ShouldUseCachedDeviceAddress(e.InterfaceName, e.IP) {
			e = driver.PreferLiveCable(ctx, e)
			cachedAddr := net.JoinHostPort(e.IP, plainPort)
			switch {
			case e.MTLS && e.Port > 0:
				// Last-known-good direct dial: the advertised mTLS endpoint
				// with the entry's org's cert first, TCP-bounded so a dead
				// IP costs at most lkgTCPConnectTimeout.
				switch conn, mtlsErr, outcome := driver.DialCached(ctx, e, pinKey); outcome {
				case LkgProfileFailed:
					return nil, nil, mtlsErr
				case LkgConnected:
					return conn, mtlsErr, nil
				case LkgHandshakeFailed:
					// The host answered TCP — it's alive, just didn't
					// hand back a usable mTLS connection. The ordinary
					// cached-IP ladder (and its diagnostics) still have
					// value, so fall through to it verbatim.
					plaintextAddr, fromCache = cachedAddr, true
				case LkgDeadTCP:
					// The cached IP didn't even answer TCP. Running the
					// ladder against it would just burn its budget on a
					// black hole, so skip the fromCache path entirely —
					// fromCache stays false, and the flow below
					// re-resolves originalAddr fresh, exactly like the
					// stale-cache retry would have done, minus the
					// wasted ladder attempt.
				}
			case driver.LkgTCPAlive(cachedAddr):
				// LKG-ineligible entry (no advertised mTLS endpoint to
				// direct-dial), but the cached-IP fromCache ladder below
				// still needs the same dead-IP bound the LKG path gets,
				// otherwise a stale entry here is unbounded.
				plaintextAddr, fromCache = cachedAddr, true
			default:
				if tlsDebug {
					fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] lkg-ineligible %s: tcp pre-check failed, skipping cached-IP ladder\n", cachedAddr)
				}
			}
		}
	}
	candidates := []string{plaintextAddr}
	switch {
	case fromCache:
		// A live cached IP: dial it directly (the block above already set it as
		// plaintextAddr); the stale-cache retry below re-resolves if it fails.
	case len(extraCandidates) > 0:
		// The caller (the picker) already resolved every interface this
		// multi-homed device was seen at; use them verbatim rather than
		// re-resolving plaintextAddr, which — being a literal IP — would
		// short-circuit to itself and drop the siblings.
		candidates = extraCandidates
	default:
		candidates = driver.ResolveAddrCandidates(ctx, plaintextAddr)
	}

	conn, mtlsErr, err := driver.DialTarget(ctx, driver.NewTargetCandidates(pinKey, candidates))
	if errors.Is(err, errReadProfile) {
		return nil, nil, err
	}
	if fromCache && !driver.CachedReachable(ctx, conn, err) {
		// A cached address is a HINT, never a fact. Whatever went wrong against
		// it — nothing listening, or a real handshake that a real device
		// rejected — the next thing to establish is whether that address is
		// still where this device lives, so re-resolve and retry before drawing
		// any conclusion from the failure.
		//
		// This used to skip the retry for handshake-rejection-class errors, on
		// the reasoning that a completed handshake proves the address wasn't
		// stale. That reasoning does not survive a network that rotates DHCP
		// leases: the cached address gets handed to a DIFFERENT device, that
		// device answers and legitimately fails the check, and the guard then
		// declined to look anywhere else — wedging the entry and reporting a
		// correct pin as an identity problem. A handshake proves something
		// answered, not that the right something answered at the right place.
		switch {
		case ctx.Err() != nil:
			// No budget left for a retry that can only fail the same way —
			// leave the caller's own context-deadline handling to report it.
		default:
			retryAddrs := driver.ResolveAddrCandidates(ctx, originalAddr)
			if hasUntriedAddr(retryAddrs, candidates) {
				// Re-resolve exactly as the cache-miss path would (OS resolver,
				// then mDNS browse) and retry the identical ladder once, now
				// across every address the name answers to. A stale cache entry
				// must never make a reachable device look unreachable.
				//
				// The retry runs only when resolution turned up an address we
				// have NOT already dialled — otherwise it is a second identical
				// ladder for no new information. Note the retry passes the FULL
				// fresh list, not just the untried part, so its primary stays
				// the best-ordered address: the primary is what decides the
				// plaintext-suppression verdict (see mtlsWalk), and reordering
				// it here would let a retry reach a different conclusion about
				// the same device.
				if conn != nil {
					conn.Close()
				}
				conn, mtlsErr, err = driver.DialTarget(ctx, driver.NewTargetCandidates(pinKey, retryAddrs))
			}
		}
	}
	return conn, mtlsErr, err
}

// hasUntriedAddr reports whether fresh contains an address that is not in
// tried — the "re-resolution turned up somewhere new to look" test.
//
// Membership, not list equality: the cached path has dialled exactly ONE address,
// so comparing the two lists wholesale said "different" for every name that
// resolves to more than one address, making the retry unconditional and
// re-dialling the cached address for nothing.
func hasUntriedAddr(fresh, tried []string) bool {
	seen := make(map[string]bool, len(tried))
	for _, addr := range tried {
		seen[addr] = true
	}
	for _, addr := range fresh {
		if !seen[addr] {
			return true
		}
	}
	return false
}

// CacheFastPathReachable reports whether conn — the device-cache fast path's
// dial result — actually answers, bounding its own probe by whatever is left
// of ctx's deadline so it can never eat time a subsequent stale-cache retry
// needs (callers typically wrap the whole connect in a 3-5s context). A
// successful mTLS connection was already verified by a real network probe
// inside dialAgentLadder (GetAgentVersion against mtlsProbeTimeout); a
// plaintext gRPC connection is lazy (grpc.NewClient never dials until the
// first RPC), so without an explicit probe here a stale cached IP would sail
// through as a false "success" and only fail later, deep inside a command,
// instead of triggering the stale-cache retry above.
func CacheFastPathReachable(ctx context.Context, conn *grpcclient.AgentConnection, err error) bool {
	if err != nil || conn == nil {
		return false
	}
	if conn.IsMTLS {
		return true
	}
	probeTimeout := AgentPlaintextProbeTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < probeTimeout {
			probeTimeout = remaining
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	resp, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
	if probeErr == nil {
		conn.CacheAgentVersion(resp)
	}
	return probeErr == nil
}

// CacheConnectSuccess best-effort upserts the device cache with the IP that
// conn actually dialed for originalAddr's host, so subsequent connects to the
// same DNS/mDNS name hit cachedDeviceHostEntry's fast path. Guards, in order:
//   - only DNS/mDNS-name hosts — a literal-IP host has nothing to learn;
//   - only hosts shaped like a real mDNS device name (isMDNSShapedHost) —
//     FQDNs/tunnel relays and "localhost" are never advertised over mDNS, so
//     minting a fabricated identity for them would be actively wrong;
//   - only when conn actually dialed a literal IP — when resolution failed
//     entirely, the raw hostname can fall all the way through to
//     grpcclient.Connect unchanged, and storing a NAME in the IP field would
//     poison the next cachedDeviceHostEntry lookup with exactly the ".local"
//     resolution gap issue #1155 exists to work around.
//
// Callers must only invoke this once liveness is actually confirmed (a real
// probe, not a lazy plaintext "connect"): connectAgentAtAddressWithProvisionedHint
// after its dial-ladder or plaintext probe, and resolveTargetInner's broker-hit
// branch after the broker's health probe.
//
// When an existing entry (any age) already matches this hostname (by
// normalizeMDNSHost equality — e.g. a discovery scan's TXT-id-keyed row),
// this refreshes only that entry's IP/Port/LastSeen under its existing ID/
// DisplayName, via Upsert's non-zero-wins merge — never minting a second row
// under a different key for the same physical device, and never wiping the
// existing entry's probed AgentVersion/OS fields (this connect-only sighting
// carries none). Cache-write errors are ignored: this must never fail an
// otherwise-successful connect.
func (driver *Dialer) CacheConnectSuccess(originalAddr string, conn *grpcclient.AgentConnection) {
	if conn == nil || conn.Host == "" || net.ParseIP(conn.Host) == nil {
		return
	}
	host, portStr, err := net.SplitHostPort(originalAddr)
	if err != nil || net.ParseIP(host) != nil || !IsMDNSShapedHost(host) {
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return
	}
	// Prefer the endpoint the connection actually dialed (mTLS port when the
	// ladder stepped to port+1) over originalAddr's port — otherwise a
	// named-device connect (plaintext :50051 in originalAddr) would clobber
	// discovery's advertised mTLS port in the cache on every command.
	if _, connPortStr, splitErr := net.SplitHostPort(conn.Addr); splitErr == nil {
		if connPort, convErr := strconv.Atoi(connPortStr); convErr == nil {
			port = connPort
		}
	}
	cache, err := driver.LoadCache()
	if err != nil || cache == nil {
		return
	}
	entry := discoverycache.Entry{
		Hostname:      cacheHostnameForStorage(host),
		IP:            conn.Host,
		Port:          port,
		MTLS:          conn.IsMTLS,
		InterfaceName: routeInterfaceForIP(conn.Host),
	}
	if org, ok := conn.ObservedServerOrg(); ok {
		entry.OrgID = org
	}
	if existing, ok := CachedDeviceEntry(cache, host); ok {
		entry.ID, entry.DisplayName = existing.ID, existing.DisplayName
	} else {
		norm := NormalizeMDNSHost(host)
		entry.ID, entry.DisplayName = norm, norm
	}
	now := time.Now()
	cache.Upsert(entry, now)
	_ = cache.Flush(now)
}

// cacheHostnameForStorage normalizes a bare mDNS-style hostname (no dot) to
// its ".local" form before it's cached, matching the shape a live mDNS
// sighting stores (see discoverycache.EntryFromDevice). normalizeMDNSHost
// equality means cachedDeviceHostEntry's match doesn't actually depend on this, but
// keeping the stored form consistent avoids a confusing on-disk mix of "orin"
// and "orin.local" for the same device. Only called after isMDNSShapedHost
// has already ruled out "localhost" and non-".local" dotted hosts.
func cacheHostnameForStorage(host string) string {
	if !strings.Contains(host, ".") {
		return host + ".local"
	}
	return host
}

// AttemptError tags a failed mTLS rung with the address it was dialled at.
// It renders exactly as the "<addr>: <err>" wrapping it replaces, so the
// diagnostics that quote the last mTLS error are unchanged; the point is that
// the address survives as data, letting provisionedAgentConnectError name the
// port that refused instead of re-parsing it out of the message.
type AttemptError struct {
	Addr string
	Err  error
}

func (e AttemptError) Error() string { return e.Addr + ": " + e.Err.Error() }

func (e AttemptError) Unwrap() error { return e.Err }

// Walk carries a candidate's certificate order, failure evidence, and
// diagnostics. Address attempts run independently; raceMTLSCandidates merges
// their evidence after every started attempt has finished.
type Walk struct {
	driver     *Dialer
	Target     Target
	AllCerts   []config.CertificateInfo
	pins       certs.PinChecker
	ProbeOrder []int
	jumped     bool
	tlsDebug   bool

	// The suppression buckets below describe the PRIMARY candidate (target.Addr)
	// and nothing else. That scoping is load-bearing in both directions.
	//
	// target.Addr is the only address the plaintext rung ever dials, so it is the
	// only address whose TLS posture may decide whether that rung is offered. Let
	// the buckets accumulate across the whole walk instead and two things break:
	// a single unreachable extra candidate contributes a non-cert failure, which
	// un-suppresses the rung and hands out an unauthenticated connection where
	// one address alone would have refused; and a single black-holed candidate
	// (whose TLS handshake times out, which isCertRejectionError counts as a
	// rejection) suppresses the rung for a primary that legitimately earned it.
	// Neither has anything to do with whether dialing target.Addr in the clear is
	// safe.
	//
	// Non-primary candidates are therefore pure routing attempts: they can only
	// ever find a working device, never change the verdict about the primary.
	//
	// primaryOwnPortCertReject — the primary's OWN port was a TLS endpoint that
	// rejected our cert (the tunnel/mTLS-only-discovery case where that port IS
	// already the mTLS port). This includes an explicit clientAuth rejection on
	// the RPC probe, but not a non-TLS preface from a plaintext port.
	PrimaryOwnPortCertReject bool
	// primaryMTLSPortCertFails / primaryMTLSPortNonCertFails — cert-rejection vs.
	// other failures at the primary's port+1 (the dedicated mTLS port in the
	// normal case).
	PrimaryMTLSPortCertFails    int
	PrimaryMTLSPortNonCertFails int
	// The primary's org and failure evidence are kept separately from the
	// walk-wide fields, which a later candidate would have overwritten.
	PrimaryObservedOrg int32
	// primaryObservedTenant is the pki-core tenant the primary's certificate
	// named. A tenant device reports org 0, so without it the diagnosis could
	// not tell which stored login the device needed.
	primaryObservedTenant string
	PrimaryLastErr        error
	// Keep explicit certificate failures when a later port is unreachable.
	// This evidence is diagnostic only; the suppression buckets stay unchanged.
	primaryCertificateErr error
	// anyCertRejection records whether ANY candidate rejected our certificate. It
	// decides nothing; it only keeps the unreachable message from claiming that
	// no certificate was ever compared when one was.
	AnyCertRejection bool
	// observedDeviceOrg is the org read from the device's server cert on a failed
	// mTLS probe (0 = none), walk-wide because promoteOrgNext consumes it.
	ObservedDeviceOrg int32
	LastMTLSErr       error
	// attempts logs every failed rung in order, so a refusal can name the
	// addresses actually dialled instead of asserting that "no endpoint
	// answered" and leaving the user to guess where we looked.
	Attempts []AttemptError
}

// PrimaryRejectedOurCert reports whether the PRIMARY candidate proved itself a
// TLS endpoint that refused our certificate: either its own port did, or every
// failure at its port+1 was a cert rejection rather than plain unreachability.
//
// It decides both whether the plaintext rung is suppressed and whether the
// caller gets chooseRejectionError's actionable diagnosis, and it reads ONLY the
// primary's buckets — the primary being the only address the plaintext rung
// dials. See the buckets' doc on mtlsWalk for what breaks in each direction when
// non-primary candidates are allowed a vote.
func (w *Walk) PrimaryRejectedOurCert() bool {
	return w.PrimaryOwnPortCertReject ||
		(w.PrimaryMTLSPortCertFails > 0 && w.PrimaryMTLSPortNonCertFails == 0)
}

func (w *Walk) RecordMTLSErr(addr string, err error, isPrimary bool) {
	if err == nil {
		return
	}
	attempt := AttemptError{Addr: addr, Err: err}
	w.LastMTLSErr = attempt
	if isPrimary {
		w.PrimaryLastErr = attempt
		// An explicit client-credential diagnosis remains actionable even if
		// later sessions fail with generic server-certificate errors.
		if IsTLSCertificateError(err) && !IsCertRefreshableError(w.primaryCertificateErr) {
			w.primaryCertificateErr = attempt
		}
	}
	w.Attempts = append(w.Attempts, attempt)
}

// DialAddr runs the two-port × every-cert rungs at ONE candidate address.
//
// The three return shapes are the walk's control flow: a live connection (stop,
// success), a refusal (stop this candidate and prevent new candidates or
// plaintext fallback), or (nil, nil) meaning "nothing answered here, try the
// next address". Already-started candidates may still authenticate the target.
func (w *Walk) DialAddr(ctx context.Context, cand string, isPrimary bool) (*grpcclient.AgentConnection, error) {
	driver := w.driver
	if driver == nil {
		driver = New()
	}
	host, portStr, err := net.SplitHostPort(cand)
	if err != nil {
		return nil, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, nil
	}
	// Try the given port first (covers explicit tunnel ports that already point
	// at the mTLS port), then fall back to port+1 (the normal case where
	// discovery returns the plaintext port and mTLS is port+1).
	// A target that requires mTLS keeps both rungs: a probe can mark a row as
	// mTLS while it still carries the plaintext port from an advertisement that
	// lags the agent's enrollment. Only the plaintext rung is withheld from it.
	mtlsAddrs := []string{cand, HostPort(host, port+1)}
	for addrIdx, mtlsAddr := range mtlsAddrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for pos := range w.ProbeOrder {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			i := w.ProbeOrder[pos]
			var conn *grpcclient.AgentConnection
			var tlsErr error
			if w.Target.Expected == nil && !w.Target.Pinned() {
				// No saved identity: the device's certificate is verified
				// against the trust roots only, and the device decides
				// whether it accepts ours.
				conn, tlsErr = grpcclient.ConnectWithTLSFirstContact(ctx, mtlsAddr, &w.AllCerts[i], w.pins)
			} else {
				conn, tlsErr = grpcclient.ConnectWithTLSExpecting(ctx, mtlsAddr, &w.AllCerts[i], w.pins, w.Target.Expected)
			}
			if tlsErr != nil {
				if errors.Is(tlsErr, certs.ErrExpectedDeviceIdentity) {
					return nil, tlsErr
				}
				w.RecordMTLSErr(mtlsAddr, tlsErr, isPrimary)
				if w.tlsDebug {
					fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] ConnectWithTLS(%s) error: %v\n", mtlsAddr, tlsErr)
				}
				if isPlaintextPortTLSError(tlsErr) {
					if isPrimary && addrIdx == 1 {
						w.PrimaryMTLSPortNonCertFails++
					}
					break
				}
				continue
			}
			// grpc.NewClient is lazy — verify the connection actually works with
			// a fast probe before committing to mTLS. Every candidate is already
			// a literal IP, so this only needs to cover TCP + the TLS handshake;
			// the old 8s budget (which also covered .local mDNS resolution) made
			// an unreachable mTLS port cost 8s before the plaintext fallback.
			probeCtx, cancel := context.WithTimeout(ctx, ProbeTimeout)
			resp, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
			cancel()
			if probeErr == nil {
				conn.CacheAgentVersion(resp)
				RememberCertOrg(host, w.AllCerts[i].OrganizationID)
				return conn, nil
			}
			w.RecordMTLSErr(mtlsAddr, probeErr, isPrimary)
			if im, mismatched := driver.IdentityMismatch(conn); mismatched {
				conn.Close()
				// The device is wrong, so trying another certificate or port at
				// this address cannot help. Stop scheduling new candidates and
				// forbid plaintext, but let already-started candidates finish:
				// another address may still authenticate the requested device
				// after this address was reassigned by DHCP.
				//
				// refusalKey, not PinKey: the pin that produced this constraint
				// may be filed under one of the device's other names, and that
				// is the key `wendy device unpin` has to be handed to clear it.
				return nil, IdentityRefusal(w.Target.RefusalKey(), im)
			}
			if pm, mismatched := driver.PinMismatch(conn); mismatched {
				conn.Close()
				// The SPKI store rejected the peer's public key. Apply the same
				// candidate and fallback rules as an identity mismatch. Preserve
				// the typed refusal because gRPC's handshake wrapper otherwise
				// hides the reason and the recovery steps.
				return nil, SpkiRefusal(w.Target.RefusalKey(), pm)
			}
			if w.tlsDebug {
				fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] GetAgentVersion(%s) error: %v\n", mtlsAddr, probeErr)
			}
			if conn.TCPDialError() != nil || isPlaintextPortTLSError(probeErr) {
				// Either the dial never reached TCP or the peer answered in
				// plaintext (not TLS). Another client certificate cannot change
				// either outcome, so advance to the next port without repeating
				// doomed handshakes.
				conn.Close()
				if isPrimary && addrIdx == 1 {
					w.PrimaryMTLSPortNonCertFails++
				}
				break
			}
			if org, ok := conn.ObservedServerOrg(); ok {
				w.ObservedDeviceOrg = org
				if isPrimary {
					w.PrimaryObservedOrg = org
				}
				// The device just named its own org. Try that org's cert next
				// rather than grinding through the remaining ones in their
				// original order. Purely a reordering of certs we already hold —
				// the trust decision stays with BuildServerVerifyConnection
				// (expected-org, ML-DSA chain, SPKI pin), so an org claimed by a
				// hostile server only ever gets shown a cert this loop would
				// have shown it anyway. Each candidate may reorder once, so
				// repeated org claims cannot reshuffle its ladder indefinitely.
				if !w.jumped && PromoteOrgNext(w.ProbeOrder, pos, w.AllCerts, org) {
					w.jumped = true
				}
			}
			if tenant, ok := conn.ObservedServerTenant(); ok && isPrimary {
				w.primaryObservedTenant = tenant
			}
			conn.Close()
			certRejected := IsCertRejectionError(cand, probeErr)
			if certRejected {
				w.AnyCertRejection = true
			}
			if !isPrimary {
				continue
			}
			if addrIdx == 0 {
				if certRejected {
					w.PrimaryOwnPortCertReject = true
				}
			} else {
				if certRejected {
					w.PrimaryMTLSPortCertFails++
				} else {
					w.PrimaryMTLSPortNonCertFails++
				}
			}
		}
	}
	return nil, nil
}

// WithCerts races candidate addresses with a short stagger. Each
// tries usable org credentials against its own port and port+1. Plaintext is
// considered only after every candidate fails to produce an authenticated one.
//
// allCerts must include expired credentials: transport filters them when valid
// alternatives exist, while diagnostics need the complete stored snapshot.
//
// Candidates arrive already resolved; this function does no name resolution of
// its own. They are normally literal IP:port, but resolveAddrCandidates returns
// the original host:port unchanged when resolution fails, so a candidate may
// still be a name — deliberately, to leave gRPC's own resolver as the last
// fallback. connectWithAutoTLSDiagnostics calls this for every connect —
// resolved-address and device-cache fast path alike, including the fast path's
// re-resolve retry — so all of them share this exact ladder.
//
// Walking the candidates is what makes a name with several addresses usable. The
// ladder used to be handed one pre-resolved address, so a single unreachable one
// — a stale AAAA record, a DHCP lease the device no longer holds — ended the
// whole connect; and when the device was pinned, it ended it with a message
// about identity for what was really a routing failure.
//
// target.PinKey and target.Expected are what the user asked for, and they make
// this the single point where the identity rules hold: a wrong peer stops new
// candidates and forbids plaintext, while an already-started candidate can still
// authenticate the requested device. A host with any pin is never offered the
// plaintext rung.
func (driver *Dialer) WithCerts(ctx context.Context, target Target, allCerts []config.CertificateInfo) (*grpcclient.AgentConnection, error, error) {
	if target.pinErr != nil {
		return nil, nil, target.pinErr
	}
	if len(allCerts) > 0 && target.Expected == nil && target.Pinned() {
		// A saved binding too old to name a device (organization only) must
		// never turn into a plaintext attempt or a first-contact connection.
		// A device with no saved binding at all is dialled below.
		refusal := OrgOnlyBindingError{Key: target.RefusalKey()}
		return nil, refusal, refusal
	}
	candidates := target.DialCandidates()
	walk := &Walk{driver: driver, Target: target, tlsDebug: os.Getenv("WENDY_TLS_DEBUG") != ""}
	tryCloud := len(allCerts) > 0 && len(candidates) > 0
	if tryCloud {
		// Cloud discovery can bind a different asset under the same name.
		// Only verified enrollment or an explicit unpin retires a local key.
		tryCloud = !driver.HasSavedLocalDeviceKey(target.PinKey)
	}
	if tryCloud {
		walk.pins = OpenPinStore()
		// Probe the organisation that last authenticated against this host
		// first. With certs for several orgs loaded, the default order makes
		// every command pay a doomed handshake per non-matching org (see
		// certorder.go). Purely a reordering — the remaining certs still follow
		// in their original order, so a stale hint costs nothing extra.
		primaryHost, _, _ := net.SplitHostPort(target.Addr)
		preferredOrg, havePreferredOrg := PreferredCertOrgForHost(primaryHost)
		// Skip expired sessions for transport when valid ones exist, but retain
		// the full snapshot for diagnosis: another org's valid certificate does
		// not erase this device's expired credential or org membership.
		walk.AllCerts = OrderCertsByOrg(PreferValidCerts(allCerts, time.Now()), preferredOrg, havePreferredOrg)
		// probeOrder indexes walk.allCerts. It starts as the caller's order and
		// is corrected at most once, in place, the first time the device's own
		// server certificate names an org we hold an untried cert for (see
		// promoteOrgNext). That correction is what saves an agent too old to
		// advertise an mDNS `orgid` TXT record from a full linear scan on a cold
		// certorder memo: BuildServerVerifyConnection fires OnServerIdentity
		// before the expected-org and chain checks, so even a rejected probe
		// tells us which org the device actually belongs to. Each concurrent
		// address attempt owns its order. The correction lands on whichever rung is
		// actually an mTLS endpoint: probing a plaintext port with TLS fails
		// before any server certificate arrives, so it observes no org.
		walk.ProbeOrder = make([]int, len(walk.AllCerts))
		for i := range walk.ProbeOrder {
			walk.ProbeOrder[i] = i
		}
		conn, refusal := driver.RaceMTLSCandidates(ctx, walk, candidates)
		// A parent timeout must not erase completed primary certificate
		// rejections. Defer cancellation until after that diagnosis, but keep
		// identity and SPKI refusals ahead of all certificate diagnostics.
		if refusal != nil && (errors.Is(refusal, ErrDeviceIdentityRefused) ||
			(!errors.Is(refusal, context.Canceled) && !errors.Is(refusal, context.DeadlineExceeded))) {
			return nil, walk.LastMTLSErr, refusal
		}
		if conn != nil {
			return conn, nil, nil
		}
	}
	// The local key: the credential of a Closed device. Tried after the cloud
	// certificates, which an enrolled device requires and which a Closed
	// device fails fast (its self-signed certificate chains to no CA we hold).
	localConn, local, localRefusal := driver.DialLocal(ctx, target, candidates)
	if localConn != nil {
		return localConn, nil, nil
	}
	if localRefusal != nil && !errors.Is(localRefusal, context.Canceled) && !errors.Is(localRefusal, context.DeadlineExceeded) {
		return nil, walk.LastMTLSErr, localRefusal
	}
	// A device that proved itself Closed on the key port explains the cloud
	// certificate's failure: it is not enrolled, so the local rung's verdict
	// (ask an owner, the keyless set) wins over clock and login advice.
	closedSeen := local.keyRefused != "" || local.verifiedProbeErr != nil
	if tryCloud && !closedSeen {
		if walk.PrimaryRejectedOurCert() {
			// A genuine cross-org mismatch (device's org is one we hold no cert
			// for) gets a clear, actionable message. A same-org failure (observed
			// org is one we have, e.g. clock skew / stale cert) or no observed org
			// falls through to the generic handshake-rejected error, which
			// connectToAgent already post-processes with clock-skew and
			// refresh-certs remedies.
			cause := walk.PrimaryLastErr
			if walk.primaryCertificateErr != nil {
				cause = walk.primaryCertificateErr
			}
			device := certs.Scope{OrgID: walk.PrimaryObservedOrg, TenantUUID: walk.primaryObservedTenant}
			if device.TenantUUID == "" && target.Expected != nil {
				// The device's own certificate never arrived (or named no
				// tenant); the pin recorded for this name still says which
				// tenant it belongs to.
				device.TenantUUID = target.Expected.TenantUUID
			}
			rejection := driver.ChooseRejectionErrorForScope(ctx, device, allCerts, cause)
			if !target.Pinned() && target.Expected == nil {
				rejection = firstContactRefusal(target.PinKey, rejection, walk.Attempts)
			}
			return nil, cause, rejection
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, walk.LastMTLSErr, err
	}
	if refusal := localDialRefusal(target, local, len(walk.AllCerts) > 0, nil); refusal != nil {
		return nil, walk.LastMTLSErr, refusal
	}
	if target.Pinned() || target.Expected != nil {
		// A host we have already reached over mTLS must never be reached
		// unauthenticated. Unlike provisionedAgentAdvertisedMTLS this rests on
		// local state, not a TXT record the attacker also controls — and on the
		// SAME resolution of that state that produced target.Expected and
		// target.refusalKey, so the three can never disagree about which pin
		// they are talking about (see dialTarget.pinned).
		//
		// Nothing answered, so no certificate ever arrived and no identity was
		// ever compared: this refusal is about reachability and says so, and it
		// is deliberately NOT an errDeviceIdentityRefused (see
		// errNoAuthenticatedEndpoint). With no stored certificate nothing was
		// dialled at all, and pinnedRefusalError reports the missing login.
		failure := PinnedHostNoAuthenticatedEndpointError(target.RefusalKey(), candidates, walk.Attempts, walk.AnyCertRejection)
		failure.PinKey = target.PinKey
		tenant := ""
		if target.Expected != nil {
			tenant = target.Expected.TenantUUID
		}
		return nil, walk.LastMTLSErr, PinnedRefusalError(failure, tenant, allCerts, time.Now())
	}
	if target.RequiresMTLS {
		return nil, walk.LastMTLSErr, ProvisionedAgentConnectError(walk.LastMTLSErr)
	}
	if local.keyRefused != "" {
		conn, err := driver.dialClosedKeyless(ctx, target, local)
		return conn, walk.LastMTLSErr, err
	}
	// The ordinary plaintext rung stays on the primary address rather than walking the
	// candidates. grpc.NewClient is lazy, so a plaintext "success" against a dead
	// address is indistinguishable from one against a live address until the
	// first RPC — walking here would spend dials that cannot report which of them
	// actually worked. The authenticated walk above is where reachability gets
	// established; cacheFastPathReachable is what proves a plaintext one.
	if local.keyErr != nil && !errors.Is(local.keyErr, fs.ErrNotExist) && driver.WarnLocalKey != nil {
		driver.WarnLocalKey(ctx, local.keyErr)
	}
	conn, err := driver.ConnectPlaintext(ctx, target.Addr)
	if err != nil {
		return conn, walk.LastMTLSErr, err
	}
	if len(allCerts) == 0 {
		// Signed out: nothing authenticated this peer either, so it carries the
		// same mark as the signed-in connection below. It is not probed first:
		// a signed-out CLI reaches whatever answers without TLS.
		conn.NoSavedIdentity = true
		return conn, walk.LastMTLSErr, nil
	}
	// Signed in, no saved binding, and no TLS endpoint accepted us: use the
	// plaintext setup port only when the device says it is not enrolled. An
	// enrolled agent never serves it.
	probeCtx, cancel := context.WithTimeout(ctx, AgentPlaintextProbeTimeout)
	state, err := DeviceProvisioning(probeCtx, conn)
	cancel()
	if _, cleaningUp := resetcleanup.Cause(err); cleaningUp {
		// The device was reset and cannot finish removing what its previous
		// enrollment left on the host. It is unenrolled, so the setup port is
		// all it serves, and it withholds its enrollment state until the
		// cleanup succeeds. Refusing it here would leave no way to read its
		// logs, update its agent or reboot it, which is how it recovers. The
		// trust is the same as for NotProvisioned: the device's own word.
		conn.NoSavedIdentity = true
		return conn, walk.LastMTLSErr, nil
	}
	if err != nil {
		conn.Close()
		return nil, walk.LastMTLSErr, err
	}
	if state.GetNotProvisioned() == nil {
		conn.Close()
		return nil, walk.LastMTLSErr, ErrEnrolledWithoutTLS
	}
	conn.NoSavedIdentity = true
	return conn, walk.LastMTLSErr, nil
}

// ErrEnrolledWithoutTLS is a device that answered on the unencrypted setup port
// but does not report itself unenrolled. A real enrolled agent serves only
// TLS, so nothing is sent to it.
var ErrEnrolledWithoutTLS = errors.New("the device answered without TLS but does not report itself as unenrolled, so the CLI will not use that connection. Check that the device name or address is correct, then retry")

// Dial is dialAgentLadderWithCerts with the CLI's stored certs
// in config order — the shape every non-fast-path caller wants.
func (driver *Dialer) Dial(ctx context.Context, target Target) (*grpcclient.AgentConnection, error, error) {
	if target.Err() != nil {
		return nil, nil, target.Err()
	}
	stored, err := driver.StoredCertificates()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errReadProfile, err)
	}
	return driver.WithCerts(ctx, target, stored)
}

// RotateCertsForOrg returns certs reordered so entries whose OrganizationID
// matches orgID come first, preserving relative order within both groups
// (a stable partition). orgID 0 (unknown) or no match returns certs
// unchanged. Never mutates the input.
func RotateCertsForOrg(certs []config.CertificateInfo, orgID int32) []config.CertificateInfo {
	if orgID == 0 {
		return certs
	}
	matched := make([]config.CertificateInfo, 0, len(certs))
	rest := make([]config.CertificateInfo, 0, len(certs))
	for _, c := range certs {
		if int32(c.OrganizationID) == orgID {
			matched = append(matched, c)
		} else {
			rest = append(rest, c)
		}
	}
	if len(matched) == 0 {
		return certs
	}
	return append(matched, rest...)
}

// IsCertRejectionError recognizes certificate rejection during the handshake or
// the agent's subsequent clientAuth check, as distinct from the client failing
// to complete the handshake because the server isn't a TLS endpoint at all.
// Matches "remote error: tls:" (server sent an alert) and other cert-specific
// signals; deliberately excludes "tls: first record does not look like a TLS
// handshake" (plaintext server probed with TLS) and plain transport errors.
// addr is the endpoint the probe was aimed at: over loopback the verdict has
// one extra exclusion, described below.
func IsCertRejectionError(addr string, err error) bool {
	if err == nil {
		return false
	}
	// A successful TLS handshake can still be followed by the agent rejecting
	// a certificate without clientAuth on the version RPC. Preserve that
	// explicit diagnosis instead of falling through to plaintext. An arbitrary
	// Unauthenticated response does not establish a refreshable cert problem.
	if status.Code(err) == codes.Unauthenticated && IsCertRefreshableError(err) {
		return true
	}
	msg := err.Error()
	// Explicit TLS rejection signals take precedence over transport details.
	if strings.Contains(msg, "remote error: tls:") || strings.Contains(msg, "certificate required") {
		return true
	}
	// QEMU's user-mode networking accepts on the host before discovering that
	// the guest port is closed. That ends the TLS probe in either EOF or a TCP
	// read reset, without a TLS alert rejecting the certificate. Only exclude
	// these over loopback: elsewhere the same failure may be an on-path reset,
	// and reading that as "not a TLS endpoint" would re-offer plaintext.
	loopbackReadReset := strings.Contains(msg, "handshake failed: read tcp ") &&
		strings.Contains(msg, ": connection reset by peer")
	if IsLoopbackHost(addr) && (strings.Contains(msg, "handshake failed: EOF") || loopbackReadReset) {
		return false
	}
	// A plaintext (unprovisioned) agent probed with TLS reports "first record
	// does not look like a TLS handshake", which gRPC wraps inside its
	// "authentication handshake failed" envelope. That is NOT a cert rejection —
	// the server simply isn't a TLS endpoint — so it must not suppress the
	// plaintext fallback. Exclude it explicitly before the broad substring match
	// below would otherwise catch the "authentication handshake failed" wrapper.
	if isPlaintextPortTLSError(err) {
		return false
	}
	return strings.Contains(msg, "authentication handshake failed")
}

// isPlaintextPortTLSError reports whether err came from probing a plaintext
// gRPC/TCP endpoint with TLS ("first record does not look like a TLS handshake").
func isPlaintextPortTLSError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "first record does not look like a TLS handshake")
}

// LoadAllCerts returns a best-effort list for discovery probes. Use Dial to
// surface profile errors and retain expired credentials for diagnostics.
func LoadAllCerts() []config.CertificateInfo {
	all, _ := storedCerts()
	return PreferValidCerts(all, time.Now())
}

// storedCerts retains expired credentials for connection diagnostics.
// Callers making probes should filter with preferValidCerts first.
func storedCerts() ([]config.CertificateInfo, error) {
	cfg, err := config.Load()
	if err != nil || len(cfg.Auth) == 0 {
		return nil, err
	}
	var all []config.CertificateInfo
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) > 0 {
			all = append(all, auth.ConnectionCertificate())
		}
	}
	return all, nil
}

// PreferValidCerts keeps only non-expired certs so the mTLS ladder doesn't
// waste rungs on a stale session (e.g. an expired "default" context) when
// another session for the device's org is still valid. It falls back to every
// cert if they're all expired, so the handshake still produces a meaningful
// "run auth login" error instead of a confusing "no certificate".
func PreferValidCerts(all []config.CertificateInfo, now time.Time) []config.CertificateInfo {
	var valid []config.CertificateInfo
	for _, cert := range all {
		if !CertExpired(cert, now) {
			valid = append(valid, cert)
		}
	}
	if len(valid) > 0 {
		return valid
	}
	return all
}

// CertExpired reports whether the certificate's leaf has passed its NotAfter.
// It uses the same tolerant decoder as config.CertificateInfo.CertificatePrincipal
// so ML-DSA/pki-core certs with trailing ASN.1 bytes parse correctly; an
// unparseable cert is treated as not-expired so it is still attempted.
func CertExpired(c config.CertificateInfo, now time.Time) bool { return accountops.CertExpired(c, now) }

// OpenPinStore loads the device pin store from the wendy config directory.
// Returns nil (without error) if the store cannot be opened, so callers can
// treat nil PinChecker as "pinning disabled" without failing the connection.
func OpenPinStore() certs.PinChecker {
	return pintarget.OpenPinStore()
}
