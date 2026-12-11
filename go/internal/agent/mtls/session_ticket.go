package mtls

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
)

// ticketMetaPrefix tags this package's entry in SessionState.Extra. Extra is a
// shared list any component may append to, so the prefix both namespaces our
// entry and versions its layout; UnwrapSession treats an absent or
// unknown-version entry as "decline resumption".
const ticketMetaPrefix = "wendy-mtls/1:"

// wireSessionTicketChecks installs WrapSession/UnwrapSession on a server TLS
// config so that session tickets carry the verified client cert's validity
// window and resumption is DECLINED — never failed — once that window lapses.
//
// Rationale: a resumed TLS 1.3 handshake skips the certificate exchange, so
// the full ML-DSA chain verification from the original handshake is trusted
// for as long as the client keeps offering a resumable ticket. The cheap
// re-check here bounds that trust to the cert's own validity window on EVERY
// resumption attempt, not just the first. Declining (returning nil, nil)
// downgrades to a full handshake, where VerifyPeerCertificate re-runs the
// complete verification and surfaces the existing error paths if the cert is
// genuinely bad — a stale ticket self-heals instead of hard-failing on every
// retry.
//
// The design spec's documented "≤7 days, less on agent restart" trust bound
// is NOT enforced by ticket lifetime alone: Go's TLS 1.3 server reissues a
// fresh ticket on EVERY connection, including resumed ones, so a client that
// simply overwrote its cached ticket on each connect could chain tickets
// indefinitely and never trigger another full ML-DSA verification, no matter
// how old the original handshake was. The actual bound is enforced
// CLIENT-side (go/internal/cli/tlscache.Cache): the client keeps only the
// ticket from its last FULL handshake and discards tickets minted on resumed
// connections (Cache.SetResumed/Put). Combined with Go's own
// maxSessionTicketLifetime (7 days) check on both this server and the client,
// that forces a full handshake — and therefore a full ML-DSA re-verification
// — at least once a week, even for a client that connects every day. The
// per-resumption cert-window re-check in this file and the client-side
// no-chaining rule are two independent layers of the same bound: this one
// catches a cert that expires mid-week; the client-side rule caps how long a
// still-valid cert's trust can be extended by resumption alone.
//
// Mesh dials are exempt from the chaining risk in a different way: with the
// anti-MITM peer pin fix in server.go's NewClientTLSConfigExpectingDevice
// (VerifyConnection re-running the pin+chain check on every resumed mesh
// connection), a resumed mesh connection re-verifies as much as a full one
// does, so ticket chaining in the in-memory meshSessionCache is harmless and
// needs no equivalent no-overwrite rule.
//
// now is injectable for handshake-level tests; production passes time.Now.
func wireSessionTicketChecks(cfg *tls.Config, notBeforeFloor time.Time, now func() time.Time) {
	wireSessionTicketChecksWithClock(cfg, now, func(wall, nb time.Time) (time.Time, time.Time) {
		return wall, effectiveVerificationTime(wall, notBeforeFloor, nb)
	})
}

func wireSessionTicketChecksWithClock(cfg *tls.Config, now func() time.Time, clockTimes func(time.Time, time.Time) (time.Time, time.Time)) {
	cfg.WrapSession = func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
		appendClientCertWindow(ss, cs)
		return cfg.EncryptTicket(cs, ss)
	}
	cfg.UnwrapSession = func(identity []byte, cs tls.ConnectionState) (*tls.SessionState, error) {
		ss, err := cfg.DecryptTicket(identity, cs)
		if err != nil || ss == nil {
			return nil, nil // undecryptable (e.g. pre-restart ticket) → full handshake
		}
		notBefore, notAfter, ok := clientCertWindowFromExtra(ss)
		base, leaf := clockTimes(now(), notBefore)
		if !ok || base.After(notAfter) || leaf.Before(notBefore) {
			return nil, nil
		}
		return ss, nil
	}
}

// appendClientCertWindow stamps the verified client leaf's validity window
// into the session state. With no peer cert (should not happen under
// RequireAnyClientCert) nothing is appended, which UnwrapSession later reads
// as "decline".
func appendClientCertWindow(ss *tls.SessionState, cs tls.ConnectionState) {
	if len(cs.PeerCertificates) == 0 {
		return
	}
	leaf := cs.PeerCertificates[0]
	meta := make([]byte, len(ticketMetaPrefix)+16)
	copy(meta, ticketMetaPrefix)
	binary.BigEndian.PutUint64(meta[len(ticketMetaPrefix):], uint64(leaf.NotBefore.Unix()))
	binary.BigEndian.PutUint64(meta[len(ticketMetaPrefix)+8:], uint64(leaf.NotAfter.Unix()))
	ss.Extra = append(ss.Extra, meta)
}

func clientCertWindowFromExtra(ss *tls.SessionState) (notBefore, notAfter time.Time, ok bool) {
	for _, entry := range ss.Extra {
		if len(entry) != len(ticketMetaPrefix)+16 || string(entry[:len(ticketMetaPrefix)]) != ticketMetaPrefix {
			continue
		}
		nb := int64(binary.BigEndian.Uint64(entry[len(ticketMetaPrefix):]))
		na := int64(binary.BigEndian.Uint64(entry[len(ticketMetaPrefix)+8:]))
		return time.Unix(nb, 0), time.Unix(na, 0), true
	}
	return time.Time{}, time.Time{}, false
}

// resumableClientWindow mirrors buildVerifyPeerCertificate's clock handling:
// expiry is checked against the real clock (the floor must never mask real
// expiry), NotBefore against effectiveVerificationTime (the floor rescues
// devices whose clock lags NTP).
func resumableClientWindow(notBefore, notAfter, realNow, floor time.Time) bool {
	if realNow.After(notAfter) {
		return false
	}
	return !effectiveVerificationTime(realNow, floor, notBefore).Before(notBefore)
}

const crlIssuersPrefix = "wendy-crl-issuers\x00"

// declineStaleResumption keeps a resumed session from failing for lack of a
// staple. A resumed TLS 1.3 client sends no certificate, so no CRL. When the
// ticket's issuers no longer have evidence current enough for a new operator
// session, decline the ticket: the same connection falls back to a full
// handshake, which carries the client's staple. Tickets record only the
// issuers whose certificates name a CRL, and none for device certificates,
// which never fail for missing evidence.
func declineStaleResumption(cfg *tls.Config, now func() time.Time) {
	wrap, unwrap := cfg.WrapSession, cfg.UnwrapSession
	cfg.WrapSession = func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
		meta := []byte(crlIssuersPrefix)
		if len(cs.PeerCertificates) > 0 {
			if id, found, err := certs.IdentityFromCert(cs.PeerCertificates[0]); err != nil || !found || id.EntityType != certs.EntityAsset {
				for _, c := range cs.PeerCertificates {
					if len(c.CRLDistributionPoints) != 0 {
						name := sha256.Sum256(c.RawIssuer)
						meta = append(meta, name[:]...)
					}
				}
			}
		}
		ss.Extra = append(ss.Extra, meta)
		return wrap(cs, ss)
	}
	cfg.UnwrapSession = func(identity []byte, cs tls.ConnectionState) (*tls.SessionState, error) {
		ss, err := unwrap(identity, cs)
		if err != nil || ss == nil {
			return ss, err
		}
		for _, entry := range ss.Extra {
			if !strings.HasPrefix(string(entry), crlIssuersPrefix) {
				continue
			}
			names := entry[len(crlIssuersPrefix):]
			for ; len(names) >= sha256.Size; names = names[sha256.Size:] {
				if !revocation.Default.SessionCurrent([sha256.Size]byte(names[:sha256.Size]), now()) {
					return nil, nil
				}
			}
		}
		return ss, nil
	}
}
