package liteenroll

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	litepb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

// DiscoverTrust bootstraps through the enrolling computer's HTTPS trust store.
// Only authenticated CA-discovery content and verified TLS trust anchors are
// provisioned; unverified peer certificates never become roots.
func DiscoverTrust(ctx context.Context, cfg *litepb.WendyConfEnrollment, endpoint string) (*http.Client, error) {
	return DiscoverTrustForProfile(ctx, cfg, endpoint, TrustProfile{}, nil)
}

// DiscoverTrustForProfile additionally checks the discovered CA algorithms
// against the selected board's advertised verifier.
func DiscoverTrustForProfile(ctx context.Context, cfg *litepb.WendyConfEnrollment, endpoint string, profile TrustProfile, reportMeshTrustIssue func(error)) (*http.Client, error) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return fmt.Errorf("CA discovery redirects are not allowed")
	}}
	if err := discoverTrustForProfile(ctx, client, cfg, endpoint, profile, reportMeshTrustIssue); err != nil {
		return nil, err
	}
	return trustHTTPClient(cfg.HttpsRoots)
}

func discoverTrust(ctx context.Context, client *http.Client, cfg *litepb.WendyConfEnrollment, endpoint string) error {
	return discoverTrustForProfile(ctx, client, cfg, endpoint, TrustProfile{}, nil)
}

func discoverTrustForProfile(ctx context.Context, client *http.Client, cfg *litepb.WendyConfEnrollment, endpoint string, profile TrustProfile, reportMeshTrustIssue func(error)) error {
	for _, bundle := range []struct {
		name string
		data []byte
	}{{"device", cfg.DeviceRoots}, {"HTTPS", cfg.HttpsRoots}} {
		if len(bundle.data) != 0 {
			if err := validateTrustDomain(bundle.data, profile, bundle.name == "device"); err != nil {
				return fmt.Errorf("existing %s roots: %w", bundle.name, err)
			}
		}
	}
	tsaRoots := cfg.TsaRoots
	if cfg.TimeUrl == DefaultTimeURL && len(tsaRoots) == 0 {
		tsaRoots = bytes.Clone(defaultTSARoots)
	}
	if cfg.TimeUrl != "roughtime" {
		if err := validateTrustDomain(tsaRoots, profile, false); err != nil {
			return fmt.Errorf("RFC 3161 enrollment requires trusted TSA roots; use the default Sigstore endpoint or supply --device-roots, --https-roots and --tsa-roots: %w", err)
		}
	}
	discoverDevice := len(cfg.DeviceRoots) == 0
	if endpoint == "" {
		// Automatic discovery can also use the configured EST service and
		// capture its HTTPS root. An explicit bootstrap URL takes precedence.
		endpoint = cfg.EstUrl
	}
	if endpoint == "" {
		endpoint = defaultESTURL(cfg.CsrUrl, cfg.TenantId)
	}
	if discoverDevice && endpoint == "" {
		return fmt.Errorf("pass --ca-certs-url for this PKI deployment, or supply --device-roots and --https-roots")
	}
	refreshURL := cfg.EstUrl
	deviceRoots := cfg.DeviceRoots
	httpsRoots := bytes.Clone(cfg.HttpsRoots)
	seen := map[string]bool{}
	for rest := httpsRoots; len(bytes.TrimSpace(rest)) > 0; {
		block, tail := pem.Decode(rest)
		if block == nil {
			return fmt.Errorf("invalid existing HTTPS roots")
		}
		seen[string(block.Bytes)] = true
		rest = tail
	}
	// Only the EST calls go to pki-core; the CSR and time targets are probed
	// for their TLS roots only, and the time service may be a third party.
	est := *client
	est.Transport = cloudrequest.CorrelationIDTransport(client.Transport)
	var targets []string
	if discoverDevice {
		targets = append(targets, endpoint, cfg.CsrUrl)
	}
	if cfg.TimeUrl != "roughtime" {
		targets = append(targets, cfg.TimeUrl)
	}
	for i, target := range targets {
		u, err := url.Parse(target)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("CA discovery requires an HTTPS URL without credentials or fragment")
		}
		fetchDeviceRoots := discoverDevice && i == 0
		method := http.MethodHead
		if fetchDeviceRoots {
			method = http.MethodGet
			algorithm := profile.chainAlgorithm()
			query, err := url.ParseQuery(u.RawQuery)
			if err != nil {
				return fmt.Errorf("invalid CA discovery query: %w", err)
			}
			if values, ok := query["chain_algorithm"]; ok && (len(values) != 1 || values[0] != algorithm) {
				return fmt.Errorf("CA discovery chain_algorithm conflicts with the firmware's enrollment profile")
			}
			if algorithm != "" {
				query.Set("chain_algorithm", algorithm)
				u.RawQuery = query.Encode()
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
		if err != nil {
			return err
		}
		if fetchDeviceRoots && profile.chainAlgorithm() != "" {
			req.Header.Set(liteAnchorHeader, liteAnchorIssued)
		}
		c := client
		if fetchDeviceRoots {
			c = &est
		}
		resp, err := c.Do(req)
		if err != nil {
			return fmt.Errorf("discovering PKI trust from %s: %w", u.Host, err)
		}
		if resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
			resp.Body.Close()
			return fmt.Errorf("CA discovery HTTPS connection was not verified")
		}
		for _, chain := range resp.TLS.VerifiedChains {
			if len(chain) == 0 {
				continue
			}
			root := chain[len(chain)-1]
			if !root.IsCA {
				resp.Body.Close()
				return fmt.Errorf("HTTPS chain does not terminate at a CA")
			}
			if !seen[string(root.Raw)] {
				seen[string(root.Raw)] = true
				httpsRoots = append(httpsRoots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})...)
			}
		}
		if fetchDeviceRoots {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128*1024+1))
			resp.Body.Close()
			if readErr != nil {
				return readErr
			}
			if resp.StatusCode != http.StatusOK {
				return cloudrequest.Correlate(resp, fmt.Errorf("CA discovery returned HTTP %d", resp.StatusCode))
			}
			if len(body) > 128*1024 {
				return fmt.Errorf("CA discovery response too large")
			}
			if profile.chainAlgorithm() != "" {
				deviceRoots, err = p256DiscoveryRoots(body, resp.Header, cfg.TenantId)
			} else {
				deviceRoots, err = discoveryRootsForProfile(body, resp.Header.Get("Content-Type"), profile)
			}
			if err != nil {
				if profile.chainAlgorithm() != "" {
					return fmt.Errorf("PKI did not provide the requested P-256 device chain; no cloud asset was reserved: %w", err)
				}
				return err
			}
			// Legacy discovery also accepts PEM and binary CMS. Only save a
			// discovered URL if its response uses the board's EST transport format.
			media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			payload := bytes.TrimSpace(body)
			algorithm := profile.chainAlgorithm()
			algorithms := resp.Header.Values(chainAlgorithmHeader)
			matchesProfile := len(algorithms) == 0
			if algorithm != "" {
				matchesProfile = len(algorithms) == 1 && algorithms[0] == algorithm
			}
			if refreshURL == "" && media == "application/pkcs7-mime" &&
				len(payload) > 0 && payload[0] != 0x30 && !bytes.HasPrefix(payload, []byte("-----")) && matchesProfile {
				// A bootstrap endpoint may exceed the firmware URL limit.
				refreshURL, _ = estRefreshURL(endpoint)
			}
			classical := profile.chainAlgorithm() != ""
			if classical || profile.meshTrust {
				discovered, err := discoveryCertificates(body, resp.Header.Get("Content-Type"))
				if err != nil {
					return err
				}
				path, regular, pathErr := discoverLitePath(ctx, &est, u, cfg.TenantId, classical, discovered)
				var anchor *x509.Certificate
				if classical {
					anchor = discovered[0] // the one issued Lite Device CA (p256DiscoveryRoots)
					if pathErr == nil {
						pathErr = checkAnchorMatchesPath(anchor, path)
					}
					if pathErr != nil {
						return fmt.Errorf("PKI did not provide a Lite Device CA tied to the verified platform chain; no cloud asset was reserved: %w", pathErr)
					}
				}
				if profile.meshTrust {
					meshErr := pathErr
					var meshRoots, intermediates []byte
					if meshErr == nil {
						meshRoots, intermediates, meshErr = discoverMeshTrust(path, regular, anchor, cfg.TenantId, deviceRoots)
					}
					if meshErr == nil {
						meshErr = validateTrustBundleForProfile(meshRoots, profile)
					}
					if meshErr == nil {
						deviceRoots, cfg.LiteDeviceIntermediates = meshRoots, intermediates
					} else if reportMeshTrustIssue != nil {
						reportMeshTrustIssue(meshErr)
					}
				}
			}
		} else {
			resp.Body.Close()
		}
	}
	if err := validateTrustDomain(httpsRoots, profile, false); err != nil {
		return fmt.Errorf("discovered HTTPS roots: %w", err)
	}
	cfg.DeviceRoots, cfg.TsaRoots, cfg.HttpsRoots = deviceRoots, tsaRoots, httpsRoots
	cfg.EstUrl = refreshURL
	cfg.ProvisionTrust = true
	return nil
}

func defaultESTURL(csrURL, tenant string) string {
	csr, err := url.Parse(csrURL)
	if err != nil {
		return ""
	}
	suffix, ok := strings.CutPrefix(csr.Host, "csr.")
	if !ok || suffix == "" {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: "est." + suffix,
		Path: "/.well-known/est/" + tenant + "/cacerts"}).String()
}

func hostedESTURL(csrURL, tenant string) string {
	u, err := url.Parse(csrURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" ||
		u.EscapedPath() != "/v1/"+tenant || u.RawQuery != "" || u.ForceQuery {
		return ""
	}
	switch u.Host {
	case "csr.pki.wendy.dev", "csr.dev.pki.wendy.dev", "csr.pki.wendy.sh", "csr.dev.pki.wendy.sh":
		return defaultESTURL(csrURL, tenant)
	default:
		return ""
	}
}

// SetESTURL saves an explicit refresh endpoint independently of the URL
// used to bootstrap the board's trust. An omitted override keeps the default.
func SetESTURL(cfg *litepb.WendyConfEnrollment, endpoint string) error {
	if endpoint == "" {
		return nil
	}
	resolved, err := estRefreshURL(endpoint)
	if err != nil {
		return fmt.Errorf("--est-url: %w", err)
	}
	cfg.EstUrl = resolved
	return nil
}

func estRefreshURL(endpoint string) (string, error) {
	if endpoint == "" {
		return "", nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("CA discovery requires an HTTPS URL without credentials or fragment")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", fmt.Errorf("invalid CA discovery query: %w", err)
	}
	// These two selectors depend on the enrolled identity. Leave deployment
	// query parameters intact and let the board select its requested chain.
	query.Del("chain_algorithm")
	query.Del("full_chain")
	u.RawQuery = query.Encode()
	u.ForceQuery = false
	if u.Path == "" {
		u.Path = "/"
	}
	if len(u.String()) > 256 {
		return "", fmt.Errorf("CA discovery URL exceeds the board's 256-byte limit")
	}
	return u.String(), nil
}

// EST responses contain untrusted intermediates as well as roots. Install only
// self-issued CAs from the authenticated discovery response.
func discoveryRootsForProfile(body []byte, contentType string, profile TrustProfile) ([]byte, error) {
	certs, err := discoveryCertificates(body, contentType)
	if err != nil {
		return nil, err
	}
	var roots []byte
	seen := map[string]bool{}
	for _, cert := range certs {
		if cert.IsCA && bytes.Equal(cert.RawIssuer, cert.RawSubject) && !seen[string(cert.Raw)] {
			seen[string(cert.Raw)] = true
			roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
		}
	}
	if err := validateTrustBundleForProfile(roots, profile); err != nil {
		return nil, fmt.Errorf("discovered device roots: %w", err)
	}
	return roots, nil
}

func discoveryCertificates(body []byte, contentType string) ([]*x509.Certificate, error) {
	return estcacerts.ParseCertificates(body, contentType)
}
