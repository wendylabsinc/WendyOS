package commands

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func runOIDCEnrollDevice(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, orgOverride int32, directoryURL string) error {
	identity, name, err := runOIDCEnrollDeviceIdentity(ctx, conn, auth, name, orgOverride, directoryURL)
	if err != nil {
		return err
	}
	next, err := verifyAndSaveEnrollment(ctx, conn, auth, identity, name)
	if next != nil && next != conn {
		next.Close()
	}
	return err
}

func runOIDCEnrollDeviceIdentity(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, orgOverride int32, directoryURL string) (*certs.WendyIdentity, string, error) {
	if orgOverride != 0 {
		return nil, "", fmt.Errorf("--org is for legacy enrollment; OIDC enrollment uses the selected session's tenant")
	}
	if conn == nil || conn.Conn == nil {
		return nil, "", fmt.Errorf("no device connection for ACME enrollment")
	}
	// An enrolled board's own name is taken by itself; say it is enrolled instead.
	if err := cloudenroll.CheckAgentEnrollment(ctx, conn.Conn); err != nil {
		return nil, "", err
	}
	offline := offlineEnrollmentRequested(ctx)
	agent := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn)
	var observed peer.Peer
	var staged string
	if offline {
		var err error
		observed, staged, err = offlineEnrollmentStatus(ctx, agent)
		if err != nil {
			return nil, "", err
		}
	}

	var org string
	if staged == "" {
		org = cachedCloudOrganizationName(auth)
		var err error
		name, err = enrollmentDeviceName(conn, name, newNameChecker(ctx, auth), org)
		if err != nil {
			return nil, "", err
		}
	}

	// Keep the UUID already reserved for a first-boot handoff.
	deviceID := staged
	if deviceID == "" {
		deviceID = uuid.NewString()
	}
	cfg, err := cloudenroll.EnrollmentConfig(auth, deviceID, directoryURL)
	if err != nil {
		return nil, "", err
	}
	if auth.CloudGRPC == "" {
		return nil, "", fmt.Errorf("OIDC session has no Cloud gRPC endpoint")
	}

	rpcCtx := ctx
	if offline {
		rpcCtx, err = prepareOfflineEnrollment(ctx, agent, observed, staged, cfg.DirectoryURL)
		if err != nil {
			return nil, "", err
		}
		if staged != "" {
			resp, err := agent.StartACMEProvisioning(rpcCtx, &agentpbv2.StartACMEProvisioningRequest{
				CloudHost: auth.CloudGRPC, DirectoryUrl: cfg.DirectoryURL, DeviceId: cfg.DeviceID,
			})
			if err != nil {
				return nil, "", fmt.Errorf("completing staged enrollment: %w", err)
			}
			expected, _ := cfg.PrincipalURI()
			if resp.GetPrincipalUri() != expected {
				return nil, "", fmt.Errorf("agent returned an unexpected enrollment identity")
			}
			identity, err := certs.ParseDevicePrincipal(expected)
			return &identity, "", err
		}
	}

	if !offline {
		if err := cloudenroll.CheckDeviceInternet(ctx, conn.Conn, cfg.DirectoryURL); err != nil {
			return nil, "", err
		}
	}
	hw, err := cloudenroll.ReadHardware(ctx, conn.Conn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v; enrolling without hardware details.\n", err)
	}

	tokenCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, "", err
	}
	cloudConn, err := dialCloudGRPC(auth)
	if err != nil {
		return nil, "", err
	}
	defer cloudConn.Close()

	fmt.Printf("Enrolling %s with PKI...\n", name)
	var assetID string
	retry := nameRetry{interactive: isInteractiveTerminal(), noTTYHint: noTTYHintEnroll, validate: validateHostnameArg, maxLen: maxHostnameLen, org: org}
	err = retryTakenDeviceName(&name, retry, func(name string) (err error) {
		cfg, assetID, err = cloudenroll.MintEAB(tokenCtx, cloudConn, auth, cfg, name, hw)
		return err
	})
	if errors.Is(err, tui.ErrCancelled) {
		return nil, "", ErrUserCancelled
	}
	if err != nil {
		return nil, "", err
	}

	resp, err := agent.StartACMEProvisioning(rpcCtx, &agentpbv2.StartACMEProvisioningRequest{
		CloudHost: auth.CloudGRPC, DirectoryUrl: cfg.DirectoryURL, DeviceId: cfg.DeviceID,
		EabKeyId: cfg.EABKeyID, EabHmacKey: cfg.EABHMACKey,
	})
	if status.Code(err) == codes.Unimplemented {
		return nil, "", reservedEnrollmentError(auth, assetID, fmt.Errorf("Cloud registered asset %s, but this agent does not support direct PKI enrollment; update the agent (the device name is now reserved in Cloud)", assetID))
	}
	if err != nil {
		return nil, "", reservedEnrollmentError(auth, assetID, fmt.Errorf("Cloud registered asset %s, but device PKI enrollment failed (the device name is now reserved in Cloud): %w", assetID, err))
	}
	expected, _ := cfg.PrincipalURI()
	if resp.GetPrincipalUri() != expected {
		return nil, "", fmt.Errorf("agent returned an unexpected enrollment identity")
	}
	if !offline {
		fmt.Printf("Device enrolled (name: %s, identity: %s, asset: %s).\n", name, resp.GetPrincipalUri(), assetID)
	}
	identity, err := certs.ParseDevicePrincipal(expected)
	return &identity, name, err
}

// reservedEnrollmentError attaches the command that removes the asset Cloud
// reserved for an enrollment the device then failed. The EAB is single-use and
// gone with this process, so the reservation cannot be resumed, and a retry
// under the same name is refused as taken until the asset is removed.
func reservedEnrollmentError(auth *config.AuthConfig, assetID string, err error) error {
	return withNextSteps(err, "Remove the reserved asset before enrolling again: wendy cloud device unenroll --device "+shellQuoteArg(reservedAssetSelector(auth, assetID)))
}

// reservedAssetSelector names the asset together with its Cloud endpoint and
// tenant, so the removal reaches the session that reserved it whichever
// sign-in is current. An asset that cannot be scoped is named by its ID.
func reservedAssetSelector(auth *config.AuthConfig, assetID string) string {
	if auth == nil || len(auth.Certificates) == 0 {
		return assetID
	}
	scoped := (cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: auth.Certificates[0].TenantUUID(), AssetUUID: assetID}).String()
	if selector, ok, err := parseCloudDeviceSelector(scoped); !ok || err != nil || selector.TenantUUID == "" {
		return assetID
	}
	return scoped
}
