package liteenroll

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
)

// discoverLitePath fetches the parent-signed Lite Device CA path (full_chain)
// and verifies it up to the roots of the tenant's regular EST answer, both
// over authenticated HTTPS. For an ML-DSA board, discovered is that answer.
func discoverLitePath(ctx context.Context, client *http.Client, endpoint *url.URL,
	tenant string, classical bool, discovered []*x509.Certificate) (path, regular []*x509.Certificate, err error) {
	regularURL := *endpoint
	query := regularURL.Query()
	query.Del("chain_algorithm")
	query.Del("full_chain")
	regularURL.RawQuery = query.Encode()
	regular = discovered
	if classical {
		if regular, _, err = estcacerts.Fetch(ctx, client, &regularURL); err != nil {
			return nil, nil, err
		}
	}
	liteURL := regularURL
	query.Set("chain_algorithm", estcacerts.Classical)
	query.Set("full_chain", "true")
	liteURL.RawQuery = query.Encode()
	signed, algorithm, err := estcacerts.Fetch(ctx, client, &liteURL)
	if err != nil {
		return nil, nil, err
	}
	if algorithm != estcacerts.Classical {
		return nil, nil, fmt.Errorf("EST did not confirm the parent-signed Lite CA")
	}
	path, _, err = estcacerts.LitePath(signed, estcacerts.PEM(regular), tenant, time.Now())
	if err != nil {
		return nil, nil, err
	}
	if len(path) < 2 {
		return nil, nil, fmt.Errorf("Lite CA has no tenant intermediate")
	}
	return path, regular, nil
}

// checkAnchorMatchesPath ties the issued Lite Device CA, which the CLI cannot
// verify (its Lite parent is never served), to the parent-signed Lite CA that
// verifies to the platform roots: both must have the same subject and key.
func checkAnchorMatchesPath(anchor *x509.Certificate, path []*x509.Certificate) error {
	if !bytes.Equal(anchor.RawSubject, path[0].RawSubject) || !bytes.Equal(anchor.RawSubjectPublicKeyInfo, path[0].RawSubjectPublicKeyInfo) {
		return fmt.Errorf("the Lite Device CA from discovery does not match the parent-signed Lite Device CA in the verified platform chain")
	}
	return nil
}

// discoverMeshTrust returns the board's device roots and Lite intermediates
// for mesh verification. anchor is the issued Lite Device CA of a P-256
// board, nil for an ML-DSA board.
func discoverMeshTrust(path, regular []*x509.Certificate, anchor *x509.Certificate, tenant string, roots []byte) ([]byte, []byte, error) {
	if anchor != nil {
		pins, err := meshTrustBundle(path, anchor, regular, tenant, time.Now())
		return pins, nil, err
	}
	var intermediates []byte
	for _, cert := range path {
		intermediates = append(intermediates, cert.Raw...)
	}
	if len(intermediates) > maxDeviceTrustBundle {
		return nil, nil, fmt.Errorf("Lite intermediates exceed the firmware's 32 KiB limit")
	}
	// The regular EST bundle already has the normal chain. Keep the Lite
	// path exclusively in the untrusted intermediate field.
	return roots, intermediates, nil
}

// meshTrustBundle pins anchor, the issued Lite Device CA already matched to
// path[0], with the tenant's Device Identity and Operator Authority CAs.
// path is the parent-signed Lite Device CA path under the tenant Intermediate.
func meshTrustBundle(path []*x509.Certificate, anchor *x509.Certificate, regular []*x509.Certificate, tenant string, now time.Time) ([]byte, error) {
	bundle := []*x509.Certificate{anchor}
	parent := path[1]
	label, ok := strings.CutSuffix(parent.Subject.CommonName, " Intermediate CA")
	if !ok || label == "" {
		return nil, fmt.Errorf("unexpected tenant Intermediate CA name")
	}
	roots := x509.NewCertPool()
	issuers := x509.NewCertPool()
	for _, ca := range regular {
		if ca.IsCA && bytes.Equal(ca.RawSubject, ca.RawIssuer) && ca.CheckSignatureFrom(ca) == nil {
			roots.AddCert(ca)
		} else if ca.IsCA {
			issuers.AddCert(ca)
		}
	}
	var devices, operators bool
	for _, ca := range regular {
		if !ca.IsCA || !ca.MaxPathLenZero || clockskew.Window("CA certificate", ca.NotBefore, ca.NotAfter, now) != nil ||
			!bytes.Equal(ca.RawIssuer, parent.RawSubject) {
			continue
		}
		paths, err := ca.Verify(x509.VerifyOptions{Roots: roots, Intermediates: issuers, CurrentTime: now,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		if err != nil || len(paths) == 0 || len(paths[0]) < 3 {
			continue
		}
		switch ca.Subject.CommonName {
		// PKI's initial certificate and its rotated successors use the
		// public common name and persisted CA label respectively.
		case label + " Identity CA", label + " Device Identity CA":
			devices = true
		case label + " Operator Authority CA":
			operators = true
		default:
			continue
		}
		bundle = append(bundle, ca)
	}
	if !devices || !operators || len(bundle) > 8 {
		return nil, fmt.Errorf("EST did not provide a bounded set of Device and Operator Authority CAs")
	}
	return []byte(estcacerts.PEM(bundle)), nil
}
