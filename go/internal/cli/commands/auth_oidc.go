package commands

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
)

type oidcLoginOptions = browserlogin.Options

// discoverOIDCIssuerFn is indirected so command tests can verify target routing
// without contacting a live wendy-auth deployment.
var discoverOIDCIssuerFn = discoverOIDCIssuer

// discoverOIDCIssuer uses wendy-auth's identifier-first API to route an email
// address to its home realm without exposing or requiring an organization list.
// It returns "" when no realm is pinned for the email: wendy-auth answers
// "unknown" (older servers name the system realm), and the caller falls through
// to the realm-less universal flow. The system realm is never a login target.
func discoverOIDCIssuer(ctx context.Context, authBase, email string) (string, error) {
	if strings.TrimSpace(email) == "" {
		return "", fmt.Errorf("--email is required when --issuer is not set")
	}
	authBase = strings.TrimSuffix(authBase, "/")
	body, err := json.Marshal(map[string]string{"email": email})
	if err != nil {
		return "", fmt.Errorf("encoding realm discovery request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authBase+"/api/login/realm", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("building realm discovery request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cloudrequest.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("discovering organization: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", cloudrequest.Correlate(resp, fmt.Errorf("organization discovery returned %d: %s", resp.StatusCode, strings.TrimSpace(string(responseBody))))
	}
	var result struct {
		LoginURL string `json:"loginURL"`
		Realm    string `json:"realm"`
		State    string `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding organization discovery response: %w", err)
	}
	if result.State == "unknown" {
		return "", nil
	}
	slug := result.Realm
	if slug == "" && result.LoginURL != "" {
		u, err := url.Parse(result.LoginURL)
		if err != nil {
			return "", fmt.Errorf("parsing organization login URL: %w", err)
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) < 2 || parts[0] != "realms" || parts[1] == "" {
			return "", fmt.Errorf("organization discovery returned an invalid login URL")
		}
		slug = parts[1]
	}
	if slug == "" || slug == "system" {
		return "", nil
	}
	return authBase + "/realms/" + url.PathEscape(slug), nil
}

func newDPoPAccessProof(key crypto.Signer, htm, htu, accessToken string) (string, error) {
	return cloudrequest.NewDPoPAccessProof(key, htm, htu, accessToken)
}

const oidcRedirectURI = browserlogin.RedirectURI
