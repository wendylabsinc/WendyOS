// Package litechain fetches untrusted CA intermediates without enrollment or discovery state.
package litechain

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	"io"
	"net/http"
	"time"
)

func Fetch(ctx context.Context, client *http.Client, endpoint string) (string, error) {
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
	certs, err := estcacerts.ParseCertificates(body, resp.Header.Get("Content-Type"))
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
	// A PKI without full_chain support answers with the self-signed twin only.
	if !chained {
		return "", fmt.Errorf("PKI did not return the platform-chained Lite device CA; update PKI to support full_chain")
	}
	return string(chain), nil
}

// Discover uses the caller's verified HTTPS transport.
// Returned certificates remain intermediates, never new trust anchors.
func Discover(ctx context.Context, client *http.Client, pkiEndpoint, tenantID string) (string, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil || id.String() != tenantID || id == uuid.Nil {
		return "", fmt.Errorf("invalid Lite tenant")
	}
	host := cloudrequest.PKISiblingHost(pkiEndpoint, "est")
	if host == "" {
		return "", fmt.Errorf("missing Lite discovery authority")
	}
	return Fetch(ctx, client, "https://"+host+"/.well-known/est/"+tenantID+"/cacerts?chain_algorithm="+cloudrequest.EnrollmentChainP256+"&full_chain=true")
}
