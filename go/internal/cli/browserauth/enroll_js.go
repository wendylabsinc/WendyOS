//go:build js && wasm

package browserauth

import (
	"context"
	"crypto"
	"fmt"
	"net"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// FirstBootEnrollment contains only the one-use device credential. The
// operator key and access token stay in the authenticated browser worker.
type FirstBootEnrollment struct {
	acmeenroll.Config
	CloudHost string `json:"cloudHost"`
}

func (s *Session) PreEnroll(ctx context.Context, tenant, name string, dial func(context.Context, string) (net.Conn, error)) (*FirstBootEnrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tenant == "" || tenant != s.profile.Tenant || s.certificate.TenantUUID() != tenant || s.tokens.Access == "" {
		return nil, fmt.Errorf("sign in to the selected Wendy Cloud organization before enrollment")
	}
	if err := s.refreshCloudToken(ctx); err != nil {
		return nil, err
	}
	settings := s.settings()
	auth := &config.AuthConfig{CloudGRPC: settings.CloudGRPC, PKIEndpoint: settings.IdentityEndpoint, OAuthIssuer: s.meta.Issuer, DPoPPrivateKey: s.privatePEM, Certificates: []config.CertificateInfo{s.certificate}}
	cfg, err := cloudenroll.EnrollmentConfig(auth, uuid.NewString(), "")
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{clouddefaults.TunnelDialer(func(ctx context.Context) (net.Conn, error) { return dial(ctx, settings.CloudGRPC) }), grpc.WithTransportCredentials(insecure.NewCredentials())}
	opts = append(opts, cloudrequest.DPoPDialOptions(auth, func(context.Context) (string, crypto.Signer, error) { return s.tokens.Access, s.key, nil })...)
	conn, err := grpc.NewClient("passthrough:///"+settings.CloudGRPC, opts...)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	cfg, _, err = cloudenroll.MintEAB(ctx, conn, auth, cfg, name, nil)
	if err != nil {
		return nil, err
	}
	return &FirstBootEnrollment{Config: cfg, CloudHost: settings.CloudGRPC}, nil
}
