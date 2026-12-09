package mtls

import (
	"bytes"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	circlSign "github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
	"github.com/wendylabsinc/wendy/go/internal/shared/timefmt"
	"go.uber.org/zap"
)

// maxCertLifetime is the maximum accepted certificate validity window.
// Certificates valid for longer than this are rejected because they cannot be
// promptly revoked: Go's crypto/tls does not fetch CRL distribution points
// during the TLS handshake, and doing so from server code introduces SSRF
// vectors, cache-poisoning risk, and availability dependencies.
//
// The value is 732 days (2 × 365 + 2) to cover any real-world "2-year"
// certificate whose validity window includes a leap-year Feb 29 (max 731 days).
const maxCertLifetime = certs.MaxPeerCertificateLifetime

// maxClockSkewTolerance is the maximum amount by which the NotBefore floor may
// be advanced to accommodate a cert issued after provisioning. When the device
// clock is behind notBeforeFloor, effectiveNow is capped at
// notBeforeFloor+maxClockSkewTolerance so that a cert with NotBefore far in the
// future (e.g. years ahead) cannot be accepted by a device with a stuck clock.
const maxClockSkewTolerance = certs.MaxCertificateClockSkew

// checkCertificateLifetime enforces the independent certificate lifetime ceiling.
func checkCertificateLifetime(leaf *x509.Certificate) error {
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	if lifetime > maxCertLifetime {
		return fmt.Errorf("certificate lifetime %v exceeds maximum %v; reissue with a shorter validity window", lifetime, maxCertLifetime)
	}
	return nil
}

var (
	oidMLDSA65 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 18}
	oidMLDSA87 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 19}
)

type algID struct {
	Algorithm  asn1.ObjectIdentifier
	Parameters asn1.RawValue `asn1:"optional"`
}

type certOuter struct {
	TBSCertificate     asn1.RawValue
	SignatureAlgorithm algID
	Signature          asn1.BitString
}

type spkiOuter struct {
	Algorithm algID
	PublicKey asn1.BitString
}

func parseCertsFromPEM(chainPEM []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := chainPEM
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			// ML-DSA certs produce "trailing data" because pki-core appends extra
			// bytes after the outer SEQUENCE. Strip them by reading exactly one
			// ASN.1 element and re-parsing.
			var raw asn1.RawValue
			if _, asn1Err := asn1.Unmarshal(block.Bytes, &raw); asn1Err == nil {
				cert, err = x509.ParseCertificate(raw.FullBytes)
			}
		}
		if err != nil {
			continue
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

func certSigAlgOID(cert *x509.Certificate) (asn1.ObjectIdentifier, error) {
	var outer certOuter
	if _, err := asn1.Unmarshal(cert.Raw, &outer); err != nil {
		return nil, fmt.Errorf("parsing certificate ASN.1: %w", err)
	}
	return outer.SignatureAlgorithm.Algorithm, nil
}

func issuerPublicKeyBytes(issuer *x509.Certificate) (asn1.ObjectIdentifier, []byte, error) {
	var s spkiOuter
	if _, err := asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &s); err != nil {
		return nil, nil, fmt.Errorf("parsing SubjectPublicKeyInfo: %w", err)
	}
	return s.Algorithm.Algorithm, s.PublicKey.Bytes, nil
}

func mldsaScheme(oid asn1.ObjectIdentifier) (circlSign.Scheme, error) {
	switch {
	case oid.Equal(oidMLDSA65):
		return mldsa65.Scheme(), nil
	case oid.Equal(oidMLDSA87):
		return mldsa87.Scheme(), nil
	default:
		return nil, fmt.Errorf("unsupported ML-DSA OID: %v", oid)
	}
}

// isMLDSACert reports whether cert holds an ML-DSA key and is ML-DSA signed.
func isMLDSACert(cert *x509.Certificate) bool {
	keyOID, _, err := issuerPublicKeyBytes(cert)
	if err != nil {
		return false
	}
	sigOID, err := certSigAlgOID(cert)
	if err != nil {
		return false
	}
	_, keyErr := mldsaScheme(keyOID)
	_, sigErr := mldsaScheme(sigOID)
	return keyErr == nil && sigErr == nil
}

// oidDeviceTrustTier is pki-core's DeviceTrustTier extension (Wendy PEN, sub
// 2); its value is the tier as a UTF8String.
var oidDeviceTrustTier = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 65441, 2}

// clientLeafAllowed is the allow-list for client leaves, keyed on what a leaf
// holds, never on a marker it lacks: an ML-DSA leaf, or a Wendy Lite board.
// The two exceptions below are temporary and each is deleted in one place.
func clientLeafAllowed(leaf *x509.Certificate, legacyTrust bool) bool {
	return isMLDSACert(leaf) || isLiteBoard(leaf) || legacyTrust || tierABFallbackException(leaf)
}

var errClientLeafRefused = errors.New("this device accepts only post-quantum client certificates; sign in again with 'wendy auth login'")

// CheckClientLeaf runs clientLeafAllowed for a verifier trusting anchors, for
// client paths that verify their chain outside this package (mesh operators).
func CheckClientLeaf(leaf *x509.Certificate, anchors []*x509.Certificate) error {
	if clientLeafAllowed(leaf, legacyCloudException(anchors)) {
		return nil
	}
	return errClientLeafRefused
}

// isLiteBoard reports a Tier-C device leaf. pki-core sets the tier from the
// issuing profile and issues tier C only under the tenant's P-256 Lite Device
// CA, so the leaf is ECDSA-signed, names a device and carries tier "C".
func isLiteBoard(leaf *x509.Certificate) bool {
	if leaf.SignatureAlgorithm != x509.ECDSAWithSHA256 || !isDevicePrincipal(leaf) {
		return false
	}
	for _, ext := range leaf.Extensions {
		if ext.Id.Equal(oidDeviceTrustTier) {
			var tier string
			rest, err := asn1.UnmarshalWithParams(ext.Value, &tier, "utf8")
			return err == nil && len(rest) == 0 && tier == "C"
		}
	}
	return false
}

// legacyCloudException: DELETE WITH LEGACY CLOUD. A device enrolled with
// legacy Cloud trusts only its anchors (GCP CAS or the local dev CA), which are
// never ML-DSA, and legacy operator and device leaves are P-256. The anchors
// come from this device's own enrollment, never from the peer.
func legacyCloudException(anchors []*x509.Certificate) bool {
	for _, anchor := range anchors {
		if isMLDSACert(anchor) {
			return false
		}
	}
	return true
}

// tierABFallbackException: OPEN QUESTION (WDY-3620), delete once ruled out.
// pki-core may still issue a P-256 Tier A/B device leaf as a config-allowed
// fallback. Such a leaf names a device and is signed directly by an ML-DSA
// pki-core CA (the signature is verified with the chain).
func tierABFallbackException(leaf *x509.Certificate) bool {
	sigOID, err := certSigAlgOID(leaf)
	if err != nil {
		return false
	}
	_, err = mldsaScheme(sigOID)
	return err == nil && isDevicePrincipal(leaf)
}

// isDevicePrincipal reports whether leaf names exactly one tenant device.
func isDevicePrincipal(leaf *x509.Certificate) bool {
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return false
	}
	id, err := certs.ParsePrincipal(principal)
	return err == nil && principal == "spiffe://wendy.sh/tenant/"+id.TenantUUID+"/device/"+id.EntityID
}

// verifyMLDSASignature checks that issuer signed cert using ML-DSA.
func verifyMLDSASignature(issuer, cert *x509.Certificate) error {
	sigOID, err := certSigAlgOID(cert)
	if err != nil {
		return err
	}

	scheme, err := mldsaScheme(sigOID)
	if err != nil {
		return err
	}

	_, pubKeyBytes, err := issuerPublicKeyBytes(issuer)
	if err != nil {
		return err
	}

	pk, err := scheme.UnmarshalBinaryPublicKey(pubKeyBytes)
	if err != nil {
		return fmt.Errorf("parsing ML-DSA public key: %w", err)
	}

	opts := &circlSign.SignatureOpts{Context: ""}
	if !scheme.Verify(pk, cert.RawTBSCertificate, cert.Signature, opts) {
		return fmt.Errorf("ML-DSA signature verification failed")
	}
	return nil
}

// effectiveVerificationTime returns the clock used for NotBefore checks.
// effectiveNow applies the NotBefore floor; when the device clock is behind
// notBeforeFloor (NTP not yet synced), it additionally advances up to the
// cert's NotBefore so a cert issued just after provisioning is not spuriously
// rejected — capped at notBeforeFloor+maxClockSkewTolerance so a cert whose
// NotBefore is further in the future is still rejected on a stuck clock.
// Shared by the full ML-DSA verifier and the session-ticket re-check
// (session_ticket.go) so the two can never drift apart.
func effectiveVerificationTime(realNow, notBeforeFloor, certNotBefore time.Time) time.Time {
	return certs.CertificateLeafTime(realNow, notBeforeFloor, certNotBefore, realNow.Before(notBeforeFloor))
}

// buildVerifyPeerCertificate returns a VerifyPeerCertificate callback that
// handles both standard (RSA/ECDSA) and ML-DSA-signed certificate chains.
// logger may be nil, in which case no logging is performed.
// notBeforeFloor is used as a lower bound on the current time for NotBefore
// checks: if the device clock is behind the floor (e.g. RTC reset to epoch
// before NTP sync), effectiveNow = max(time.Now(), notBeforeFloor) is used
// so that certs issued at provisioning time are still accepted. Pass a zero
// time.Time to disable the floor.
func buildVerifyPeerCertificate(caPool *x509.CertPool, caCerts []*x509.Certificate, logger *zap.Logger, notBeforeFloor time.Time) func([][]byte, [][]*x509.Certificate) error {
	verify := buildPeerCertificateVerifierWithCache(caPool, caCerts, logger, notBeforeFloor, newPeerPathCache())
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		_, err := verify(rawCerts, time.Now())
		return err
	}
}

// NewPeerCertificateVerifier verifies against configured CA trust and returns
// the expiry of the path that actually verified. Unlike the general mTLS
// loopback policy, the local leaf is not an independent trust anchor. Peer leaves
// must be non-CA certificates with explicit clientAuth usage. The leaf profile,
// current time and checkCertificateLifetime's validity-window policy are checked on every
// call; CRL updates invalidate cached paths, and a listed certificate is
// refused. Missing or expired CRL evidence never fails this verifier. A bounded,
// short-lived cache reuses only signature/path verification for exact chains.
// New roots or policy require a new verifier and therefore a fresh cache.
func NewPeerCertificateVerifier(chainPEM string, logger *zap.Logger, notBeforeFloor time.Time) (func([][]byte, time.Time) (time.Time, error), error) {
	caPool, caCerts, err := peerCertificateTrust(chainPEM)
	if err != nil {
		return nil, err
	}
	return buildPeerCertificateVerifierWithCache(caPool, caCerts, logger, notBeforeFloor, newPeerPathCache()), nil
}

// PeerTrustAnchors returns the DER of each certificate that
// NewPeerCertificateVerifier trusts as an anchor for chainPEM.
func PeerTrustAnchors(chainPEM string) ([][]byte, error) {
	_, caCerts, err := peerCertificateTrust(chainPEM)
	if err != nil {
		return nil, err
	}
	anchors := make([][]byte, len(caCerts))
	for i, ca := range caCerts {
		anchors[i] = ca.Raw
	}
	return anchors, nil
}

// peerCertificateTrust excludes leaf certificates even if enrollment material
// duplicates them in the CA bundle. Otherwise crypto/x509 can treat the leaf
// itself as a trust anchor and bypass its issuer's expiry. General mTLS's
// explicit loopback policy does not use this mesh-only trust builder.
func peerCertificateTrust(chainPEM string) (*x509.CertPool, []*x509.Certificate, error) {
	if chainPEM == "" {
		return nil, nil, fmt.Errorf("CA chain PEM is required to verify client certificates; device may need to be re-provisioned")
	}
	parsed, err := parseCertsFromPEM([]byte(chainPEM))
	if err != nil {
		return nil, nil, fmt.Errorf("parsing chain PEM: %w", err)
	}
	caPool := x509.NewCertPool()
	var caCerts []*x509.Certificate
	for _, ca := range parsed {
		if !ca.BasicConstraintsValid || !ca.IsCA || ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			continue
		}
		caPool.AddCert(ca)
		caCerts = append(caCerts, ca)
	}
	if len(caCerts) == 0 {
		return nil, nil, fmt.Errorf("parsing chain PEM: no eligible certificate authorities found")
	}
	return caPool, caCerts, nil
}

func buildPeerCertificateVerifier(caPool *x509.CertPool, caCerts []*x509.Certificate, logger *zap.Logger, notBeforeFloor time.Time) func([][]byte, time.Time) (time.Time, error) {
	return buildPeerCertificateVerifierWithCache(caPool, caCerts, logger, notBeforeFloor, nil)
}

func buildPeerCertificateVerifierWithCache(caPool *x509.CertPool, caCerts []*x509.Certificate, logger *zap.Logger, floor time.Time, cache *peerPathCache) func([][]byte, time.Time) (time.Time, error) {
	verify := buildPeerCertificateWindowVerifier(caPool, caCerts, logger, func(now, nb time.Time) (time.Time, time.Time) { return now, effectiveVerificationTime(now, floor, nb) }, cache, false, revocation.RevokedOnly)
	return func(raw [][]byte, now time.Time) (time.Time, error) {
		window, err := verify(raw, now, "")
		return window.NotAfter, err
	}
}

// NewPeerCertificateWindowVerifierWithPolicy uses an explicitly local clock
// policy and returns the intersection of dates on its actual verified path.
func NewPeerCertificateWindowVerifierWithPolicy(chainPEM string, logger *zap.Logger, policy certs.CertificateTimePolicy) (func([][]byte, time.Time) (certs.CertificateWindow, error), error) {
	pool, roots, err := peerCertificateTrust(chainPEM)
	if err != nil {
		return nil, err
	}
	verify := buildPeerCertificateWindowVerifier(pool, roots, logger, func(wall, nb time.Time) (time.Time, time.Time) {
		base := policy.BaseTime(wall)
		return base, policy.LeafTimeAtBase(base, nb)
	}, newPeerPathCache(), true, revocation.RevokedOnly)
	return func(raw [][]byte, now time.Time) (certs.CertificateWindow, error) { return verify(raw, now, "") }, nil
}

// buildPeerCertificateWindowVerifier returns the verifier behind every peer
// certificate check in this package. Its last argument is the address of the
// connection that presented the chain and is used only in the rejection log;
// callers that verify a chain outside a handshake pass "".
func buildPeerCertificateWindowVerifier(caPool *x509.CertPool, caCerts []*x509.Certificate, logger *zap.Logger, clockTimes func(time.Time, time.Time) (time.Time, time.Time), cache *peerPathCache, leafOnly bool, level revocation.Level) func([][]byte, time.Time, string) (certs.CertificateWindow, error) {
	legacyTrust := legacyCloudException(caCerts)
	return func(rawCerts [][]byte, realNow time.Time, remote string) (certs.CertificateWindow, error) {
		if cache != nil {
			cache.observe()
		}
		if len(rawCerts) == 0 {
			return certs.CertificateWindow{}, fmt.Errorf("no client certificate presented")
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return certs.CertificateWindow{}, fmt.Errorf("parsing client certificate: %w", err)
		}
		// Apply the leaf profile before consulting the path cache, including
		// when a mesh transport revalidates a chain restored from a TLS ticket.
		// Issuer certificates may remain unrestricted; these are leaf checks.
		if leaf.IsCA {
			return certs.CertificateWindow{}, fmt.Errorf("peer certificate must not be a CA certificate")
		}
		hasClientAuth := false
		for _, usage := range leaf.ExtKeyUsage {
			if usage == x509.ExtKeyUsageClientAuth {
				hasClientAuth = true
				break
			}
		}
		if !hasClientAuth {
			return certs.CertificateWindow{}, fmt.Errorf("peer certificate requires explicit clientAuth usage")
		}
		if !clientLeafAllowed(leaf, legacyTrust) {
			logCertRejection(logger, leaf, errClientLeafRefused, realNow, realNow, remote)
			return certs.CertificateWindow{}, errClientLeafRefused
		}
		// A device's revocation has its own authority channel; its certificate
		// never fails for lack of a CRL. The role comes from the leaf that the
		// path verification below still has to authenticate.
		level := level
		if id, found, idErr := certs.IdentityFromCert(leaf); idErr == nil && found && id.EntityType == certs.EntityAsset {
			level = revocation.RevokedOnly
		}
		baseNow, effectiveNow := clockTimes(realNow, leaf.NotBefore)
		// These checks also run when the cryptographic path is reused. A clock
		// floor may accommodate NotBefore, but must never mask real expiry.
		if baseNow.After(leaf.NotAfter) {
			expiredErr := fmt.Errorf("certificate expired (notAfter=%v)", leaf.NotAfter)
			logCertRejection(logger, leaf, expiredErr, realNow, realNow, remote)
			return certs.CertificateWindow{}, expiredErr
		}
		if effectiveNow.Before(leaf.NotBefore) {
			err := fmt.Errorf("certificate not valid before %v", leaf.NotBefore)
			logCertRejection(logger, leaf, err, realNow, effectiveNow, remote)
			return certs.CertificateWindow{}, err
		}
		if err := checkCertificateLifetime(leaf); err != nil {
			logCertRejection(logger, leaf, err, realNow, effectiveNow, remote)
			return certs.CertificateWindow{}, err
		}
		var window certs.CertificateWindow
		if cache == nil {
			window, err = verifyPeerCertificateWindow(leaf, rawCerts, caPool, caCerts, baseNow, effectiveNow, leafOnly, level)
		} else {
			window, err = cache.verifyWindow(rawCerts, baseNow, effectiveNow, func(chain [][]byte, _ time.Time) (certs.CertificateWindow, error) {
				// The cache owns these exact bytes before verification starts.
				parsed, err := x509.ParseCertificate(chain[0])
				if err != nil {
					return certs.CertificateWindow{}, err
				}
				return verifyPeerCertificateWindow(parsed, chain, caPool, caCerts, baseNow, effectiveNow, leafOnly, level)
			})
		}
		if err != nil {
			logCertRejection(logger, leaf, err, realNow, effectiveNow, remote)
			return certs.CertificateWindow{}, err
		}
		if leafOnly && !window.Valid() {
			return certs.CertificateWindow{}, fmt.Errorf("certificate path has no common validity window")
		}
		return window, nil
	}
}

func verifyPeerCertificatePath(leaf *x509.Certificate, raw [][]byte, pool *x509.CertPool, roots []*x509.Certificate, wall, effective time.Time) (time.Time, error) {
	window, err := verifyPeerCertificateWindow(leaf, raw, pool, roots, wall, effective, false, revocation.RevokedOnly)
	return window.NotAfter, err
}

// verifyPeerCertificateWindow verifies immutable chain constraints and signatures.
// The caller applies current leaf validity and revocation policy separately.
func verifyPeerCertificateWindow(leaf *x509.Certificate, rawCerts [][]byte, caPool *x509.CertPool, caCerts []*x509.Certificate, realNow, effectiveNow time.Time, leafOnly bool, level revocation.Level) (certs.CertificateWindow, error) {
	// Build an intermediates pool from the rest of the chain presented by the client.
	intermediates := x509.NewCertPool()
	var peerCAs []*x509.Certificate
	for _, rawCert := range rawCerts[1:] {
		if intermediate, parseErr := x509.ParseCertificate(rawCert); parseErr == nil {
			intermediates.AddCert(intermediate)
			peerCAs = append(peerCAs, intermediate)
		}
	}

	// Try standard Go verification first (handles RSA/ECDSA chains).
	// CurrentTime uses effectiveNow so that certs issued at provisioning are
	// accepted when the device clock has not yet synced via NTP.
	opts := x509.VerifyOptions{
		Roots:         caPool,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		CurrentTime:   effectiveNow,
	}
	// Try standard Go verification first (handles RSA/ECDSA chains).
	verifyLeaf := leaf
	if leafOnly {
		// Only the original, separately bounded leaf NotBefore check may use
		// grace. A shallow metadata copy lets crypto/x509 check every other
		// constraint at BaseTime; RawTBSCertificate/signature bytes stay exact.
		opts.CurrentTime = realNow
		if effectiveNow.Before(leaf.NotBefore) {
			return certs.CertificateWindow{}, fmt.Errorf("certificate not yet valid")
		}
		if realNow.Before(leaf.NotBefore) {
			copy := *leaf
			copy.NotBefore = realNow
			verifyLeaf = &copy
		}
	}
	paths, stdErr := verifyLeaf.Verify(opts)
	var window certs.CertificateWindow
	if stdErr != nil {
		stdErr = certs.ClassifyIssuerFailure(stdErr, leaf, peerCAs, caCerts, x509.ExtKeyUsageClientAuth, realNow, effectiveNow)
		// Only fall back to ML-DSA verification when the leaf cert uses an ML-DSA
		// signature algorithm; for all other failures return the standard error.
		sigOID, oidErr := certSigAlgOID(leaf)
		if oidErr != nil {
			return certs.CertificateWindow{}, stdErr
		}
		if _, schemeErr := mldsaScheme(sigOID); schemeErr != nil {
			return certs.CertificateWindow{}, stdErr
		}
		var mldsaErr error
		window, mldsaErr = certs.VerifyLivePeerCertificateChainWindow(leaf, peerCAs, caCerts, x509.ExtKeyUsageClientAuth, realNow, effectiveNow, level)
		if mldsaErr != nil {
			return certs.CertificateWindow{}, mldsaErr
		}
	} else {
		// Every returned path verified. Choose the path whose earliest
		// certificate expiry is latest, without including unrelated input.
		for _, path := range paths {
			candidate := certs.CertificateWindow{NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}
			for i, certificate := range path {
				if i == 0 {
					continue
				} // Preserve original leaf dates, not the copy.
				candidate = candidate.Intersect(certs.CertificateWindow{NotBefore: certificate.NotBefore, NotAfter: certificate.NotAfter})
			}
			if candidate.NotAfter.After(window.NotAfter) {
				window = candidate
			}
		}
		if window.NotAfter.IsZero() {
			return certs.CertificateWindow{}, fmt.Errorf("no certificate issuer path valid at verification time")
		}
		// A leaf trusted directly as its own anchor has no issuer to consult:
		// a node never refuses its own identity.
		if err := revocation.Default.CheckPaths(paths, realNow, level); err != nil {
			return certs.CertificateWindow{}, err
		}
	}
	return window, nil
}

// logCertRejection logs a WARN when a client cert is rejected, with a clock
// skew hint when the error indicates the cert is not yet valid. realNow is the
// device clock; effectiveNow is the floored clock verification actually used, and
// the two differ by however far the floor carried the device. remote is the
// address the certificate arrived from, so the line says which machine holds
// it; when the chain was not verified on a connection it is "" and the field
// is left out.
func logCertRejection(logger *zap.Logger, leaf *x509.Certificate, err error, realNow, effectiveNow time.Time, remote string) {
	if logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("subject", leaf.Subject.CommonName),
		zap.Time("notBefore", leaf.NotBefore),
		zap.Time("notAfter", leaf.NotAfter),
		zap.Time("clock", realNow),
		zap.Error(err),
	}
	if remote != "" {
		// The interceptor's RPC-level rejections use the same key, so one
		// search for an address finds both.
		fields = append(fields, zap.String("remote", remote))
	}
	msg := "mTLS client certificate rejected"
	// Only hint at clock skew when the verification clock is behind the cert's
	// NotBefore. String-matching on the error text would also fire for expired
	// certs, pointing operators at the wrong remediation (NTP sync won't help an
	// expired cert).
	if effectiveNow.Before(leaf.NotBefore) {
		// Report the device clock's own lag, which is what the operator has to fix.
		// effectiveNow may already have been carried forward by the floor, so the
		// gap verification failed on understates how far back the clock is.
		clockLag := leaf.NotBefore.Sub(realNow)
		msg += ": certificate not yet valid — this device's clock is " +
			timefmt.Skew(clockLag) +
			" behind the time the certificate was issued. Check the clock (timedatectl status);" +
			" push a verified time from a host on this network with: wendy device sync-time"
		fields = append(fields,
			zap.Duration("clockLag", clockLag),
			zap.Duration("verifyLag", leaf.NotBefore.Sub(effectiveNow)))
	}
	logger.Warn(msg, fields...)
}

// verifyMLDSAClientCert verifies a client leaf cert against the trusted CA certs
// using ML-DSA signature verification. It checks validity and that the leaf was
// signed by a trusted CA. effectiveNow is max(realNow, notBeforeFloor) and is
// used only for the leaf NotBefore check so that certs issued at provisioning are
// accepted when the device clock has not yet synced via NTP. realNow is the
// unmodified clock snapshot; all NotAfter and CA NotBefore checks use it so the
// floor cannot mask expiry or make an immature CA appear valid.
func verifyMLDSAClientCert(leaf *x509.Certificate, trustedCAs []*x509.Certificate, realNow, effectiveNow time.Time) error {
	if effectiveNow.Before(leaf.NotBefore) || realNow.After(leaf.NotAfter) {
		return fmt.Errorf("certificate not valid at current time (NotBefore=%v NotAfter=%v)", leaf.NotBefore, leaf.NotAfter)
	}

	// Mirror the standard verifier's EKU check: the cert must allow clientAuth
	// (or be unrestricted, i.e. have no ExtKeyUsage set).
	if len(leaf.ExtKeyUsage) > 0 {
		hasClientAuth := false
		for _, eku := range leaf.ExtKeyUsage {
			if eku == x509.ExtKeyUsageClientAuth || eku == x509.ExtKeyUsageAny {
				hasClientAuth = true
				break
			}
		}
		if !hasClientAuth {
			return fmt.Errorf("certificate is not valid for client authentication")
		}
	}

	var lastErr error
	foundSubject := false
	for _, ca := range trustedCAs {
		if !bytes.Equal(ca.RawSubject, leaf.RawIssuer) {
			continue
		}
		foundSubject = true
		if realNow.Before(ca.NotBefore) || realNow.After(ca.NotAfter) {
			lastErr = fmt.Errorf("CA certificate %q not valid at current time", ca.Subject.CommonName)
			continue
		}
		if !ca.BasicConstraintsValid || !ca.IsCA {
			lastErr = fmt.Errorf("certificate %q is not a CA", ca.Subject.CommonName)
			continue
		}
		if ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			lastErr = fmt.Errorf("certificate %q is not permitted to sign certificates", ca.Subject.CommonName)
			continue
		}
		if err := verifyMLDSASignature(ca, leaf); err != nil {
			lastErr = fmt.Errorf("invalid signature from CA %q: %w", ca.Subject.CommonName, err)
			continue
		}
		return nil
	}

	if !foundSubject {
		return fmt.Errorf("client certificate issuer not found in trusted CA pool")
	}
	return lastErr
}
