package cloudrelay

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// ConnectionSetupTimeout includes TCP/TLS and HTTP/2 startup over a borrowed
// mesh uplink. Callers' shorter contexts and signed admission deadlines still win.
const ConnectionSetupTimeout = time.Minute

func cloudConnectBudget() grpc.DialOption {
	return grpc.WithConnectParams(grpc.ConnectParams{
		Backoff: backoff.DefaultConfig, MinConnectTimeout: ConnectionSetupTimeout,
	})
}

// brokerKeepalive keeps idle presence and relay streams from being dropped by
// NAT or load-balancer idle timeouts, and detects a dead path without waiting
// for TCP retransmission. Cloud's listeners permit a ping every 10s without
// calls (BrokerHTTP2Config.swift); faster pings are answered with GOAWAY. The
// ACK timeout matches the CLI's broker dial: a device saturated by an OS update
// can take well over 10s to read the ACK.
var brokerKeepalive = keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second, PermitWithoutStream: true}

// Public broker TLS carries no client identity. These dials share the same
// standard hostname/system-root policy, so a bounded process-local cache can
// resume their certificate exchange. Device mTLS must not use this cache.
var brokerSessionCache = tls.NewLRUClientSessionCache(64)

func publicBrokerTLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, ClientSessionCache: brokerSessionCache}
}

// withKeepalive is grpc.WithKeepaliveParams; tests swap it to observe the
// parameters each dial passes, since gRPC dial options are opaque.
var withKeepalive = grpc.WithKeepaliveParams

// DeviceEndpoint selects the end-to-end mTLS listener. The public API listener
// authenticates operators and must not receive a fabricated device XFCC header.
func DeviceEndpoint(cloud, override string) (string, error) {
	if override != "" {
		return target(override)
	}
	t, err := target(cloud)
	if err != nil {
		return "", err
	}
	host, port, _ := net.SplitHostPort(t)
	switch CanonicalAPIHost(host) {
	case "api.dev.wendy.sh":
		host = "devices.dev.wendy.sh"
	case "api.wendy.sh":
		host = "devices.wendy.sh"
	case "api.wendy.dev":
		host = "devices.wendy.dev"
	}
	return net.JoinHostPort(host, port), nil
}

// CanonicalAPIHost maps a Cloud API mirror hostname to its stack's primary
// hostname. Dev Cloud also serves its API as api.dev.wendy.dev (same listeners
// and certificate), but its device listener is devices.dev.wendy.sh and it
// signs every grant with the one issuer https://api.dev.wendy.sh. Anything
// derived from a Cloud API host must canonicalise it first.
func CanonicalAPIHost(host string) string {
	if host == "api.dev.wendy.dev" {
		return "api.dev.wendy.sh"
	}
	return host
}

// RegistryEndpoint is the Cloud registry's host:port, which operators push to
// and devices pull from: override (WENDY_REGISTRY) when set, else the
// "registry." sibling of the stack's API host (one static name per
// environment: api.dev.wendy.sh -> registry.dev.wendy.sh, api.wendy.dev ->
// registry.wendy.dev).
func RegistryEndpoint(cloud, override string) (string, error) {
	if override != "" {
		return target(override)
	}
	t, err := target(cloud)
	if err != nil {
		return "", err
	}
	host, _, _ := net.SplitHostPort(t)
	if domain, ok := strings.CutPrefix(CanonicalAPIHost(host), "api."); ok && domain != "" {
		return net.JoinHostPort("registry."+domain, "443"), nil
	}
	return "", fmt.Errorf("no registry address is known for %s; set WENDY_REGISTRY to the registry's host:port", host)
}

// LiteBrokerHost selects the Lite device relay hostname for a Cloud endpoint.
// Its TLS port is configured independently from the Cloud API port.
func LiteBrokerHost(cloud string) (string, error) {
	t, err := target(cloud)
	if err != nil {
		return "", err
	}
	host, _, _ := net.SplitHostPort(t)
	switch CanonicalAPIHost(host) {
	case "api.wendy.sh", "api.wendy.dev":
		return "tunnel.wendy.dev", nil
	case "api.dev.wendy.sh":
		return "tunnel.dev.wendy.dev", nil
	default:
		return host, nil
	}
}

func Issuer(cloud, override string) (string, error) {
	if override != "" {
		u, e := url.Parse(override)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("Cloud grant issuer must be an HTTPS URL")
		}
		return strings.TrimSuffix(override, "/"), nil
	}
	t, err := target(cloud)
	if err != nil {
		return "", err
	}
	host, port, _ := net.SplitHostPort(t)
	host = CanonicalAPIHost(host)
	if port == "443" {
		return "https://" + host, nil
	}
	return "https://" + net.JoinHostPort(host, port), nil
}
func target(endpoint string) (string, error) {
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("relay endpoint must be an HTTPS URL or host:port")
		}
		endpoint = u.Host
	}
	if strings.ContainsAny(endpoint, "/ ?#@\r\n\t") {
		return "", fmt.Errorf("invalid relay endpoint")
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		host = endpoint
		port = "443"
	}
	if host == "" || port == "" {
		return "", fmt.Errorf("empty relay endpoint")
	}
	return net.JoinHostPort(host, port), nil
}

// DialCloud authenticates the device directly with its complete normalized
// certificate chain. No client-supplied identity headers are used.
func DialCloud(endpoint, certPEM, chainPEM string, keyPEM []byte) (*grpc.ClientConn, error) {
	t, err := target(endpoint)
	if err != nil {
		return nil, err
	}
	pair, err := certs.TLSKeyPair(certPEM, chainPEM, string(keyPEM))
	if err != nil {
		return nil, err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	certs.AppendChainToPool(roots, chainPEM)
	trust, err := certs.ParseCertsFromPEM([]byte(chainPEM))
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(t)
	config := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: host, Certificates: []tls.Certificate{pair}, RootCAs: roots}
	// Standard validation handles public CAs; custom verification supports the
	// ML-DSA issuing hierarchy on Cloud's dedicated devices listener.
	config.InsecureSkipVerify = true // verification is performed below, including hostname
	config.VerifyConnection = cloudServerVerifier(host, roots, trust)
	return newCloudClient(t, credentials.NewTLS(config), true)
}

func cloudServerVerifier(host string, roots *x509.CertPool, trust []*x509.Certificate) func(tls.ConnectionState) error {
	privateRoots := x509.NewCertPool()
	for _, ca := range trust {
		privateRoots.AddCert(ca)
	}
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("Cloud presented no certificate")
		}
		leaf := cs.PeerCertificates[0]
		if err := leaf.VerifyHostname(host); err != nil {
			return err
		}
		intermediates := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			intermediates.AddCert(c)
		}
		if _, e := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); e == nil {
			// Public Web PKI can use scoped CRLs that our full-CRL manager
			// does not support. Only enroll paths rooted in Wendy trust.
			if privatePaths, err := leaf.Verify(x509.VerifyOptions{Roots: privateRoots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
				return revocation.Default.CheckPaths(privatePaths, time.Now(), revocation.RevokedOnly)
			}
			return nil
		}
		return certs.VerifyLivePeerCertificateChain(leaf, cs.PeerCertificates[1:], trust, x509.ExtKeyUsageServerAuth, time.Now(), time.Now())
	}
}

// DialBroker deliberately has no client certificate or identity metadata.
func DialBroker(endpoint string) (*grpc.ClientConn, error) {
	return dialBroker(endpoint, true)
}

func dialBroker(endpoint string, fallback bool) (*grpc.ClientConn, error) {
	t, err := target(endpoint)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(t)
	config := publicBrokerTLSConfig()
	config.ServerName = host
	return newCloudClient(t, credentials.NewTLS(config), fallback)
}
