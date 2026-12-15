package browserauth

import (
	"context"
	"crypto"
	"encoding/pem"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
)

// DashboardLogin can prove possession of a Cloud access token. It cannot
// sign operator requests, issue certificates, or connect to a device.
type DashboardLogin struct {
	Profile           Profile           `json:"profile"`
	AccessToken       string            `json:"accessToken"`
	ExpiresAt         int64             `json:"expiresAt"`
	OperatorExpiresAt int64             `json:"operatorExpiresAt"`
	PublicJWK         map[string]string `json:"publicJWK"`
	Algorithm         string            `json:"algorithm"`
	ChainDER          [][]byte          `json:"chainDER"`
	key               crypto.Signer
	origin            string
	accessUntil       int64
	certificatePEM    string
}

// RestoreDashboard can force a refresh exchange on a new visit. The result is
// independent of the operator session, including when its certificate has expired.
func (s *Session) RestoreDashboard(ctx context.Context, rotate bool) (*DashboardLogin, error) {
	separate := &Session{Client: s.Client, Store: s.Store, Settings: s.Settings, RequireHostedMCPPolicy: s.RequireHostedMCPPolicy}
	var login DashboardLogin
	profile, err := separate.restore(ctx, rotate, &login)
	if profile == nil || err != nil {
		return nil, err
	}
	return &login, nil
}

func (d *DashboardLogin) accept(s *Session, verified map[string]any, operatorUntil time.Time) (*Profile, error) {
	until, ok := verified["dashboard_session_exp"].(float64)
	access, _ := verified["exp"].(float64)
	now := time.Now()
	if _, present := verified["dashboard_session_exp"]; !present && now.Before(operatorUntil) {
		// Older issuers authorize dashboard proofs only while the certificate is valid.
		access = min(access, float64(operatorUntil.Unix()))
	} else if !ok || until < access || until != float64(int64(until)) || int64(until) <= now.Unix() {
		return nil, errors.New("Your dashboard session has ended. Sign in again")
	}
	d.Profile, d.AccessToken, d.ExpiresAt = s.profile, s.tokens.Access, int64(until)
	d.key, d.origin, d.accessUntil = s.key, s.settings().RelayIssuer, int64(access)
	d.certificatePEM = s.certificate.PemCertificate
	d.OperatorExpiresAt = operatorUntil.Unix()
	var err error
	d.PublicJWK, d.Algorithm, err = cloudrequest.OperatorPublicJWK(s.key)
	if err != nil {
		return nil, err
	}
	d.ChainDER = [][]byte{}
	if now.Before(operatorUntil) {
		for rest := []byte(s.certificate.PemCertificate + s.certificate.PemCertificateChain); len(rest) > 0; {
			block, tail := pem.Decode(rest)
			if block == nil {
				return nil, errors.New("Invalid saved operator chain")
			}
			d.ChainDER = append(d.ChainDER, block.Bytes)
			rest = tail
		}
	}
	return &d.Profile, nil
}

var rpcPath = regexp.MustCompile(`^/([A-Za-z_][A-Za-z0-9_]*\.)*[A-Za-z_][A-Za-z0-9_]*/[A-Za-z_][A-Za-z0-9_]*$`)

// Proof constructs the entire DPoP message inside the worker. Only Cloud RPCs
// on the configured broker origin can receive a proof for this access token.
func (d *DashboardLogin) Proof(htu string, slot Profile, certificatePEM string) (string, error) {
	if slot.Subject != d.Profile.Subject || slot.Tenant != d.Profile.Tenant || certificatePEM != d.certificatePEM {
		return "", errors.New("The saved dashboard account has changed")
	}
	if time.Now().Unix() >= d.accessUntil {
		return "", errors.New("The dashboard access token has expired")
	}
	path, sameOrigin := strings.CutPrefix(htu, d.origin)
	if !sameOrigin || !rpcPath.MatchString(path) {
		return "", errors.New("Invalid dashboard RPC address")
	}
	return cloudrequest.NewDPoPAccessProof(d.key, http.MethodPost, htu, d.AccessToken)
}
