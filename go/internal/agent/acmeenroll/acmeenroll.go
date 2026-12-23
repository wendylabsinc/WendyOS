// Package acmeenroll obtains a device certificate from pki-core's ACME
// frontend using an External Account Binding (EAB) staged on the device.
//
// pki-core's ACME frontend differs from a public CA in ways that are invisible
// until a request fails with a generic 4xx, so they are called out where they
// bite:
//
//   - the EAB HMAC key is hex, not base64url (see Config.EABHMACKey);
//   - newOrder accepts only the "permanent-identifier" identifier type, and its
//     value must equal the DeviceID bound to the EAB row;
//   - finalize honours the CSR public key only. The CN and the URI SANs are
//     replaced server-side with spiffe://wendy.sh/tenant/<tenant>/device/<id>,
//     so this client asserts no identity of its own.
//
// The ACME account key is persisted because an EAB is single-use: re-registering
// the same account key is idempotent, but a new account key would need a fresh
// EAB that the device has no way to obtain.
package acmeenroll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"

	"golang.org/x/crypto/acme"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// permanentIdentifier is the only identifier type pki-core's newOrder accepts
// (RFC 4043 / draft-acme-device-attest). "dns" and "ip" are rejected with 400.
const permanentIdentifier = "permanent-identifier"

// Config is the enrollment material staged on the device. The JSON tags are the
// on-disk shape written at provisioning time.
type Config struct {
	// HTTPClient scopes transport settings to this enrollment attempt.
	// It is never written to the device's configuration.
	HTTPClient *http.Client `json:"-"`

	// BeforeAccountRegistration claims a staged attempt before sending a POST.
	// Its optional undo releases a new claim only on a proven pre-payload failure.
	BeforeAccountRegistration func(context.Context) (undo func() error, err error) `json:"-"`

	// DirectoryURL is the tenant's ACME directory,
	// https://<host>/<tenant-uuid>/acme/directory. The tenant is a canonical
	// lower-case UUID and rides inside this URL, so there is no tenant field.
	DirectoryURL string `json:"directoryURL"`
	// DeviceID is stamped into the issued SPIFFE identity server-side. It must
	// equal the DeviceID bound to the EAB row or newOrder returns 403.
	DeviceID string `json:"deviceID"`
	// EABKeyID is the opaque EAB key row id used as the JWS "kid".
	EABKeyID string `json:"eabKeyID"`
	// EABHMACKey is HEX-encoded, not the base64url every other ACME CA hands
	// out. Feeding the raw string to the MAC produces a well-formed request
	// that fails with an unhelpful 401.
	EABHMACKey string `json:"eabHMACKey"`
}

func (c Config) validate() error { return c.Validate() }

// Validate checks enrollment material without registering an ACME account.
func (c Config) Validate() error {
	var missing []string
	for _, f := range []struct {
		name, value string
	}{
		{"directoryURL", c.DirectoryURL},
		{"deviceID", c.DeviceID},
		{"eabKeyID", c.EABKeyID},
		{"eabHMACKey", c.EABHMACKey},
	} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("acme enrollment config is missing %s", strings.Join(missing, ", "))
	}
	if _, err := c.PrincipalURI(); err != nil {
		return err
	}
	if _, err := hex.DecodeString(c.EABHMACKey); err != nil {
		return errors.New("EAB HMAC key must be hex-encoded")
	}
	return nil
}

// PrincipalURI returns the device identity expected from this tenant's ACME
// endpoint. Validate the endpoint before sending its single-use credential.
func (c Config) PrincipalURI() (string, error) {
	u, err := url.Parse(c.DirectoryURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid ACME directory URL")
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", errors.New("ACME directory must use HTTPS (HTTP is allowed only for loopback development servers)")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || parts[1] != "acme" || parts[2] != "directory" {
		return "", errors.New("ACME directory URL must have the path /<tenant-uuid>/acme/directory")
	}
	tenant, err := uuid.Parse(parts[0])
	if err != nil || tenant.String() != parts[0] {
		return "", errors.New("ACME directory URL must contain a canonical tenant UUID")
	}
	// Match PKI's device-name contract, including names such as fleet/box-01.
	for _, segment := range strings.Split(c.DeviceID, "/") {
		if len(segment) == 0 || len(segment) > 64 || segment == "." || segment == ".." {
			return "", errors.New("invalid ACME device ID: each path segment must contain 1–64 letters, digits, dots, underscores or hyphens, excluding . and ..")
		}
		for _, ch := range segment {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-') {
				return "", errors.New("invalid ACME device ID: use letters, digits, dots, underscores, hyphens and path separators")
			}
		}
	}
	return "spiffe://wendy.sh/tenant/" + tenant.String() + "/device/" + c.DeviceID, nil
}

// Enroll registers the device's ACME account against the staged EAB, orders a
// certificate for its DeviceID and returns the issued leaf and the
// intermediates below it, both PEM-encoded. chainPEM is empty when the server
// returns a leaf alone.
//
// accountKeyPath is the legacy account key location. New keys are stored beside
// it in a .d directory, scoped to the directory URL and device name so changing
// names after a failed enrollment cannot reuse another device's account.
// deviceKeyPEM is the device's own long-lived key, whose
// public half ends up in the issued certificate.
//
// TODO(WDY-2899): the tunnel broker dial deliberately presents leaf-only
// (internal/agent/services/tunnel_broker_client.go) because Go's TLS stack
// cannot parse pki-core's ML-DSA chain certificates. Whether the chain returned
// here can be presented there is an open ruling; this package only produces it.
func Enroll(ctx context.Context, cfg Config, accountKeyPath string, deviceKeyPEM []byte) (certPEM, chainPEM string, err error) {
	if err := cfg.validate(); err != nil {
		return "", "", err
	}

	hmacKey, err := hex.DecodeString(cfg.EABHMACKey)
	if err != nil {
		return "", "", fmt.Errorf("decoding EAB HMAC key (pki-core encodes it as hex): %w", err)
	}

	// The same enrolled identity authenticates outbound connections and serves
	// the agent's TLS API. The issuer's device profile must permit both roles.
	csrPEM, err := certs.GenerateCSR(deviceKeyPEM, cfg.DeviceID, nil,
		x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return "", "", fmt.Errorf("building device CSR: %w", err)
	}
	csrBlock, _ := pem.Decode([]byte(csrPEM))
	if csrBlock == nil {
		return "", "", errors.New("device CSR is not valid PEM")
	}

	scopedPath := scopedAccountKeyPath(accountKeyPath, cfg)
	keyPath := scopedPath
	if _, err := os.Stat(scopedPath); os.IsNotExist(err) {
		if _, err := os.Stat(accountKeyPath); err == nil {
			// Preserve retries with a pre-upgrade account and already-spent EAB.
			keyPath = accountKeyPath
		}
	}
	client, order, err := createDeviceOrder(ctx, cfg, keyPath, hmacKey)
	var accountProblem *acme.Error
	if keyPath == accountKeyPath && errors.As(err, &accountProblem) &&
		accountProblem.StatusCode == http.StatusForbidden &&
		accountProblem.ProblemType == "urn:ietf:params:acme:error:unauthorized" &&
		accountProblem.Detail == "order identifier does not match the account's authorized device" {
		// PKI returned the old account without consuming the new EAB. Keep
		// its key for retries of that identity, and use a separate account for
		// this name. Never rotate keys on network errors or other refusals.
		client, order, err = createDeviceOrder(ctx, cfg, scopedPath, hmacKey)
	}
	if err != nil {
		return "", "", err
	}
	if order.Status != acme.StatusReady {
		return "", "", fmt.Errorf("ACME order is %q, want %q: this device's profile requires an attestation challenge, which is not implemented", order.Status, acme.StatusReady)
	}

	ders, certURL, err := client.CreateOrderCert(ctx, order.FinalizeURL, csrBlock.Bytes, true)
	// CreateOrderCert also downloads the issued certificate using POST-as-GET.
	// PKI currently exposes that public resource as GET only. A nonempty
	// certURL means finalization succeeded; never retry a finalize failure here.
	var problem *acme.Error
	if certURL != "" && errors.As(err, &problem) && (problem.StatusCode == http.StatusNotFound || problem.StatusCode == http.StatusMethodNotAllowed) {
		ders, err = fetchPKICertificate(ctx, cfg.DirectoryURL, certURL, cfg.HTTPClient)
	}
	if err != nil {
		if certURL != "" {
			return "", "", fmt.Errorf("downloading issued ACME certificate: %w", err)
		}
		return "", "", fmt.Errorf("finalizing ACME order: %w", err)
	}
	if len(ders) == 0 {
		return "", "", errors.New("ACME server returned no certificate")
	}
	certPEM = encodeCerts(ders[:1])
	// Only parse the leaf: PKI's intermediate chain may use ML-DSA, which
	// crypto/x509 cannot parse. Keep that chain opaque for transport.
	if _, err := tls.X509KeyPair([]byte(certPEM), deviceKeyPEM); err != nil {
		return "", "", fmt.Errorf("ACME certificate does not match the device key: %w", err)
	}
	leaf, err := x509.ParseCertificate(ders[0])
	if err != nil {
		return "", "", fmt.Errorf("parsing ACME device certificate: %w", err)
	}
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	expected, _ := cfg.PrincipalURI() // validated before account registration
	if !ok || principal != expected {
		return "", "", fmt.Errorf("ACME certificate does not identify the expected device %s", expected)
	}
	// Enrollment switches the agent to mTLS. Reject an issuer profile that
	// would lock out inbound clients or prevent outbound authentication before
	// provisioning persists this certificate and closes the plaintext server.
	clientAuth, serverAuth := false, false
	for _, usage := range leaf.ExtKeyUsage {
		clientAuth = clientAuth || usage == x509.ExtKeyUsageClientAuth
		serverAuth = serverAuth || usage == x509.ExtKeyUsageServerAuth
	}
	if !clientAuth || !serverAuth {
		return "", "", errors.New("ACME device certificate must explicitly permit clientAuth and serverAuth; correct the PKI device profile and reissue the certificate")
	}
	return certPEM, encodeCerts(ders[1:]), nil
}

func scopedAccountKeyPath(base string, cfg Config) string {
	scope := sha256.Sum256([]byte(cfg.DirectoryURL + "\x00" + cfg.DeviceID))
	return filepath.Join(base+".d", hex.EncodeToString(scope[:])+".pem")
}

func createDeviceOrder(ctx context.Context, cfg Config, keyPath string, hmacKey []byte) (*acme.Client, *acme.Order, error) {
	// Persist before spending the single-use EAB, so a disk error cannot burn it.
	key, err := loadOrCreateAccountKey(keyPath)
	if err != nil {
		return nil, nil, err
	}
	client := &acme.Client{Key: key, DirectoryURL: cfg.DirectoryURL, HTTPClient: cfg.HTTPClient}
	if cfg.BeforeAccountRegistration != nil {
		base := cfg.HTTPClient
		if base == nil {
			base = http.DefaultClient
		}
		registration := *base
		transport := registration.Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		registration.Transport = accountRegistrationTransport{transport, cfg.BeforeAccountRegistration}
		client.HTTPClient = &registration
	}
	account := &acme.Account{ExternalAccountBinding: &acme.ExternalAccountBinding{KID: cfg.EABKeyID, Key: hmacKey}}
	_, err = client.Register(ctx, account, acme.AcceptTOS)
	client.HTTPClient = cfg.HTTPClient
	if err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, nil, fmt.Errorf("registering ACME account: %w", err)
	}
	order, err := client.AuthorizeOrder(ctx, []acme.AuthzID{{Type: permanentIdentifier, Value: cfg.DeviceID}})
	if err != nil {
		return nil, nil, fmt.Errorf("creating ACME order for device %q: %w", cfg.DeviceID, err)
	}
	return client, order, nil
}

type accountRegistrationTransport struct {
	base   http.RoundTripper
	before func(context.Context) (func() error, error)
}

func (t accountRegistrationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost {
		return t.base.RoundTrip(req)
	}
	undo, err := t.before(req.Context())
	if err != nil {
		_ = req.Body.Close()
		return nil, err
	}
	if undo == nil {
		// A previous POST on this attempt may have spent the credential.
		return t.base.RoundTrip(req)
	}
	// The marker is durable before even the POST headers. PKI cannot redeem
	// the EAB until the transport reads its signed JWS body. Synchronize the
	// first read with rollback: a late asynchronous read must fail if the
	// transport already returned a pre-send error and the claim was released.
	var once sync.Once
	var reading bool
	allowRead := func() error {
		once.Do(func() { reading = true })
		if !reading {
			return io.ErrClosedPipe
		}
		return nil
	}
	post := req.Clone(req.Context())
	post.Body = registrationBody{req.Body, allowRead}
	if req.GetBody != nil {
		post.GetBody = func() (io.ReadCloser, error) {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			return registrationBody{body, allowRead}, nil
		}
	}
	resp, err := t.base.RoundTrip(post)
	if err != nil {
		var undoErr error
		once.Do(func() { undoErr = undo() })
		if undoErr != nil {
			return nil, undoErr
		}
	}
	return resp, err
}

type registrationBody struct {
	io.ReadCloser
	allowRead func() error
}

func (b registrationBody) Read(p []byte) (int, error) {
	if err := b.allowRead(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

// fetchPKICertificate implements PKI's documented GET certificate endpoint.
// Restrict the compatibility request to the selected tenant on the same origin.
func fetchPKICertificate(ctx context.Context, directory, certURL string, baseClient *http.Client) ([][]byte, error) {
	dir, err := url.Parse(directory)
	if err != nil {
		return nil, errors.New("invalid ACME directory URL")
	}
	u, err := url.Parse(certURL)
	prefix := strings.TrimSuffix(dir.Path, "/directory") + "/cert/"
	if err != nil || u.Scheme != dir.Scheme || u.Host != dir.Host || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.EscapedPath(), prefix) || strings.TrimPrefix(u.EscapedPath(), prefix) == "" {
		return nil, errors.New("PKI certificate URL is outside the selected tenant's certificate endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, certURL, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{}
	if baseClient != nil {
		client = *baseClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PKI certificate download returned HTTP %d", resp.StatusCode)
	}
	const maxChainBytes = 256 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChainBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxChainBytes {
		return nil, errors.New("PKI certificate chain exceeds 256 KiB")
	}
	var chain [][]byte
	for len(bytes.TrimSpace(data)) > 0 {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(chain) >= 10 {
			return nil, errors.New("invalid PKI certificate chain")
		}
		chain = append(chain, block.Bytes)
		data = rest
	}
	if len(chain) == 0 {
		return nil, errors.New("PKI returned an empty certificate chain")
	}
	return chain, nil
}

func encodeCerts(ders [][]byte) string {
	var b strings.Builder
	for _, der := range ders {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	return b.String()
}

// loadOrCreateAccountKey returns the persisted ACME account key, creating and
// storing a P-256 key (ES256, which pki-core's outer-JWS allow-list accepts) on
// first use.
func loadOrCreateAccountKey(path string) (*ecdsa.PrivateKey, error) {
	switch data, err := os.ReadFile(path); {
	case err == nil:
		key, err := parseECPrivateKeyPEM(data)
		if err != nil {
			return nil, fmt.Errorf("reading ACME account key %s: %w", path, err)
		}
		return key, nil
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("reading ACME account key %s: %w", path, err)
	}

	keyPEM, err := certs.GenerateKeyPair()
	if err != nil {
		return nil, fmt.Errorf("generating ACME account key: %w", err)
	}
	key, err := parseECPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(path, []byte(keyPEM), 0o600); err != nil {
		return nil, fmt.Errorf("storing ACME account key %s: %w", path, err)
	}
	return key, nil
}

func parseECPrivateKeyPEM(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("ACME account key is not valid PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing ACME account key: %w", err)
	}
	return key, nil
}

// writeAtomic replaces path in one rename so a power loss cannot leave a
// half-written account key behind — the one file the device cannot regenerate
// on its own, since a new key would need a fresh single-use EAB.
//
// ponytail: no directory fsync, so a crash within the writeback window can
// still lose the whole file. That degrades to "no key", which is recoverable by
// re-staging, unlike a truncated one.
func writeAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".acme-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once the rename below succeeds
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
