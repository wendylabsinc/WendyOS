package enrollflow

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// PrepareACME checks the selected agent before any name or credential is reserved.
func PrepareACME(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, directoryURL string) (acmeenroll.Config, error) {
	if conn == nil || conn.Conn == nil {
		return acmeenroll.Config{}, fmt.Errorf("no device connection for ACME enrollment")
	}
	// An enrolled board's own name is taken by itself; say it is enrolled instead.
	if err := cloudenroll.CheckAgentEnrollment(ctx, conn.Conn); err != nil {
		return acmeenroll.Config{}, err
	}
	cfg, err := cloudenroll.EnrollmentConfig(auth, uuid.NewString(), directoryURL)
	if err != nil {
		return acmeenroll.Config{}, err
	}
	if auth.CloudGRPC == "" {
		return acmeenroll.Config{}, fmt.Errorf("OIDC session has no Cloud gRPC endpoint")
	}
	return cfg, nil
}

// ProvisionOptions lets interactive callers retry a name conflict before minting
// succeeds. An issued credential is never replayed.
type ProvisionOptions struct {
	Timeout       time.Duration
	HardwareError func(error)
	Reserve       func(*string, func(string) error) error
	Reserved      func(*config.AuthConfig, string, error) error
	Completed     func(name, principal, assetID string)
}

func Provision(ctx, rpcCtx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, cfg acmeenroll.Config, refresh cloudsession.RefreshAccessToken, opts ProvisionOptions) (*certs.WendyIdentity, string, error) {
	agent := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn)
	hw, err := cloudenroll.ReadHardware(ctx, conn.Conn)
	if err != nil && opts.HardwareError != nil {
		opts.HardwareError(err)
	}

	tokenCtx, err := cloudsession.Context(ctx, auth, refresh)
	if err != nil {
		return nil, "", err
	}
	cloudConn, err := cloudsession.Dial(auth, refresh)
	if err != nil {
		return nil, "", err
	}
	defer cloudConn.Close()

	var assetID string
	mint := func(name string) (err error) {
		cfg, assetID, err = cloudenroll.MintEAB(tokenCtx, cloudConn, auth, cfg, name, hw)
		return err
	}
	if opts.Reserve != nil {
		err = opts.Reserve(&name, mint)
	} else {
		err = mint(name)
	}
	if err != nil {
		return nil, "", err
	}

	reserved := func(err error) error {
		if opts.Reserved != nil {
			return opts.Reserved(auth, assetID, err)
		}
		return err
	}
	acmeCtx := rpcCtx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		acmeCtx, cancel = context.WithTimeout(rpcCtx, opts.Timeout)
		defer cancel()
	}
	resp, err := agent.StartACMEProvisioning(acmeCtx, &agentpbv2.StartACMEProvisioningRequest{
		CloudHost: auth.CloudGRPC, DirectoryUrl: cfg.DirectoryURL, DeviceId: cfg.DeviceID,
		EabKeyId: cfg.EABKeyID, EabHmacKey: cfg.EABHMACKey,
	})
	if status.Code(err) == codes.Unimplemented {
		return nil, "", reserved(fmt.Errorf("Cloud registered asset %s, but this agent does not support direct PKI enrollment; update the agent (the device name is now reserved in Cloud)", assetID))
	}
	if err != nil {
		return nil, "", reserved(fmt.Errorf("Cloud registered asset %s, but device PKI enrollment failed (the device name is now reserved in Cloud): %w", assetID, err))
	}
	expected, _ := cfg.PrincipalURI()
	if resp.GetPrincipalUri() != expected {
		return nil, "", fmt.Errorf("agent returned an unexpected enrollment identity")
	}
	if opts.Completed != nil {
		opts.Completed(name, expected, assetID)
	}
	identity, err := certs.ParseDevicePrincipal(expected)
	return &identity, name, err
}
