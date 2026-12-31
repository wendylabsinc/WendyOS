package liteenroll

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
)

const chainAlgorithmHeader = "X-Wendy-Chain-Algorithm"

// DiscoverLiteDeviceCAChain fetches the selected tenant's ML-DSA-signed Lite
// Device CA with its tenant and customer Intermediates. This is public CA
// material: callers use it only as untrusted intermediates that must chain to
// the operator session's trust bundle, never as trust anchors. Answers are
// reused per PKI endpoint and tenant for liteDeviceCAChainTTL, so a re-signed
// or revoked CA is picked up without a new login. A failure is reused for
// liteDeviceCAChainRetry, so an offline LAN fails fast instead of re-waiting.
// Concurrent callers share one in-flight fetch; each waits under its own ctx.
func DiscoverLiteDeviceCAChain(ctx context.Context, pkiEndpoint, tenantID string) (string, error) {
	key := pkiEndpoint + " " + tenantID
	liteDeviceCAChains.Lock()
	f, ok := liteDeviceCAChains.byKey[key]
	if !ok || f.stale() {
		f = &liteDeviceCAChainFetch{done: make(chan struct{})}
		liteDeviceCAChains.byKey[key] = f
		// Shared by every waiter, so one caller giving up must not cancel it;
		// discovery's own timeout bounds it.
		go func() {
			f.chain, f.err = discoverLiteDeviceCAChainUncached(context.WithoutCancel(ctx), pkiEndpoint, tenantID)
			f.fetched = time.Now()
			close(f.done)
		}()
	}
	liteDeviceCAChains.Unlock()
	select {
	case <-f.done:
		return f.chain, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

const (
	liteDeviceCAChainTTL   = 15 * time.Minute
	liteDeviceCAChainRetry = 30 * time.Second
)

type liteDeviceCAChainFetch struct {
	done    chan struct{} // closed once chain, err and fetched are set
	chain   string
	err     error
	fetched time.Time
}

func (f *liteDeviceCAChainFetch) stale() bool {
	select {
	case <-f.done:
	default:
		return false // in flight
	}
	ttl := liteDeviceCAChainTTL
	if f.err != nil {
		ttl = liteDeviceCAChainRetry
	}
	return time.Since(f.fetched) >= ttl
}

var liteDeviceCAChains = struct {
	sync.Mutex
	byKey map[string]*liteDeviceCAChainFetch
}{byKey: map[string]*liteDeviceCAChainFetch{}}

func discoverLiteDeviceCAChainUncached(ctx context.Context, pkiEndpoint, tenantID string) (string, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil || id.String() != tenantID || id == uuid.Nil {
		return "", fmt.Errorf("invalid tenant for Lite device CA discovery")
	}
	host := cloudenroll.PKISiblingHost(pkiEndpoint, "est")
	if host == "" {
		return "", fmt.Errorf("selected session has no PKI CA discovery endpoint")
	}
	endpoint := "https://" + host + "/.well-known/est/" + tenantID + "/cacerts?chain_algorithm=" + cloudrequest.EnrollmentChainP256 + "&full_chain=true"
	return fetchLiteDeviceCAChain(ctx, endpoint)
}

// fetchLiteDeviceCAChain is replaced in tests.
var fetchLiteDeviceCAChain = func(ctx context.Context, endpoint string) (string, error) {
	return discoverLiteDeviceCAChain(ctx, cloudrequest.HTTPClient, endpoint)
}

// Fetched certs are intermediates only, never anchors, so X-Wendy-Chain-Algorithm is not checked here.
func discoverLiteDeviceCAChain(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Fragment != "" {
		return "", fmt.Errorf("Lite device CA discovery requires HTTPS without credentials or fragment")
	}
	secureClient := *client
	secureClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return fmt.Errorf("Lite device CA discovery redirects are not allowed")
	}
	resp, err := secureClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("discovering Lite device CA chain: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", cloudrequest.Correlate(resp, fmt.Errorf("Lite device CA discovery returned HTTP %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024+1))
	if err != nil {
		return "", err
	}
	if len(body) > 128*1024 {
		return "", fmt.Errorf("Lite device CA discovery response too large")
	}
	certs, err := discoveryCertificates(body, resp.Header.Get("Content-Type"))
	if err != nil {
		return "", fmt.Errorf("discovering Lite device CA chain: %w", err)
	}
	var chain []byte
	chained := false
	for _, cert := range certs {
		if !cert.IsCA {
			continue
		}
		chained = chained || !bytes.Equal(cert.RawIssuer, cert.RawSubject)
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	// An old PKI without full_chain support answers with one self-issued CA.
	if !chained {
		return "", fmt.Errorf("PKI did not return the platform-chained Lite device CA; update PKI to support full_chain")
	}
	return string(chain), nil
}

// liteAnchorHeader asks pki-core for the Lite-parent-issued form of the Lite
// CAs; a server that served that form echoes it.
const liteAnchorHeader, liteAnchorIssued = "X-Wendy-Lite-Anchor", "issued"

// p256DiscoveryRoots returns the board's Lite anchor from P-256 CA discovery:
// exactly one Lite Device CA in the form the tenant Lite parent issues.
func p256DiscoveryRoots(body []byte, header http.Header, tenant string) ([]byte, error) {
	certs, err := discoveryCertificates(body, header.Get("Content-Type"))
	if err != nil {
		return nil, fmt.Errorf("discovering P-256 device trust: %w", err)
	}
	var roots []byte
	for _, cert := range certs {
		if isSelfSignedLiteCA(cert) {
			return nil, errSelfSignedLiteCA
		}
		roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	if err := validateTrustBundleForProfile(roots, TrustProfile{}); err != nil {
		return nil, fmt.Errorf("discovered device roots: %w", err)
	}
	// Older PKI servers may ignore unknown query parameters. Do not reserve a
	// credential for a new issuer after discovering a different CA hierarchy.
	values := header.Values(chainAlgorithmHeader)
	if len(values) != 1 || values[0] != cloudrequest.EnrollmentChainP256 {
		return nil, fmt.Errorf("PKI did not confirm the requested P-256 device chain; update PKI to support chain_algorithm=ECDSA_P256")
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("PKI returned %d certificates for the P-256 device chain, want only the Lite Device CA", len(certs))
	}
	if err := checkIssuedLiteDeviceCA(certs[0], tenant); err != nil {
		return nil, err
	}
	return roots, nil
}

// errSelfSignedLiteCA names the cause: only a pki-core older than the issued
// Lite CAs serves a self-signed one, and Wendy Lite firmware refuses it.
var errSelfSignedLiteCA = errors.New("PKI served a self-signed Lite CA, which Wendy Lite firmware refuses; the PKI server is too old and must be updated to serve the Lite CAs issued by the tenant's Lite Parent CA")

// errSelfSignedLiteCARoots is a self-signed Lite CA in supplied or
// firmware-pinned device roots.
var errSelfSignedLiteCARoots = errors.New("the device roots hold an old self-signed Lite CA, which Wendy Lite firmware refuses; supply new device roots with the Lite Device CA issued by the tenant's Lite Parent CA")

// isSelfSignedLiteCA reports a Lite Device or Operator CA in the self-signed
// form older PKI servers served, matching names as the firmware does.
func isSelfSignedLiteCA(c *x509.Certificate) bool {
	return c.IsCA && (anyLiteName(c, " Lite Device CA") || anyLiteName(c, " Lite Operator CA")) && isSelfSigned(c)
}

// anyLiteName reports a subject CN of any tenant's Lite CA with suffix: a
// 36-character tenant id and suffix, ignoring case as mbedTLS does.
func anyLiteName(c *x509.Certificate, suffix string) bool {
	for _, attr := range c.Subject.Names {
		v, ok := attr.Value.(string)
		if ok && attr.Type.Equal(oidCommonName) && len(v) == 36+len(suffix) && strings.EqualFold(v[36:], suffix) {
			return true
		}
	}
	return false
}

var oidCommonName = asn1.ObjectIdentifier{2, 5, 4, 3}

// checkIssuedLiteDeviceCA accepts only the tenant's Lite Device CA as issued
// by its Lite parent: a P-256 CA with pathLen 0 that may sign certificates,
// signed with ECDSA-SHA256 by "<tenant> Lite Parent CA", never self-signed.
// The board pins it as its anchor; the parent is never delivered.
func checkIssuedLiteDeviceCA(c *x509.Certificate, tenant string) error {
	if isSelfSigned(c) {
		return errSelfSignedLiteCA
	}
	if !estcacerts.IsLiteDeviceCA(c, tenant) || !c.BasicConstraintsValid || c.KeyUsage&x509.KeyUsageCertSign == 0 {
		return fmt.Errorf("PKI did not return the tenant's P-256 Lite Device CA (pathLen 0, keyCertSign)")
	}
	if c.SignatureAlgorithm != x509.ECDSAWithSHA256 || c.Issuer.CommonName != tenant+" Lite Parent CA" {
		return fmt.Errorf("PKI returned a Lite Device CA not signed with ECDSA-SHA256 by the tenant's Lite Parent CA")
	}
	return nil
}

func isSelfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) || c.CheckSignatureFrom(c) == nil
}

// DiscoverLiteDeviceCAChainWithClient uses the caller's verified HTTPS transport.
// Returned certificates remain intermediates, never new trust anchors.
func DiscoverLiteDeviceCAChainWithClient(ctx context.Context, client *http.Client, pkiEndpoint, tenantID string) (string, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil || id.String() != tenantID || id == uuid.Nil {
		return "", fmt.Errorf("invalid Lite tenant")
	}
	host := cloudenroll.PKISiblingHost(pkiEndpoint, "est")
	if host == "" {
		return "", fmt.Errorf("missing Lite discovery authority")
	}
	return discoverLiteDeviceCAChain(ctx, client, "https://"+host+"/.well-known/est/"+tenantID+"/cacerts?chain_algorithm="+cloudrequest.EnrollmentChainP256+"&full_chain=true")
}
