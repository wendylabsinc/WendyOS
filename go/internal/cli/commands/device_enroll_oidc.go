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
	cfg, err := cloudenroll.EnrollmentConfig(auth, uuid.NewString(), directoryURL)
	if err != nil {
		return nil, "", err
	}
	if auth.CloudGRPC == "" {
		return nil, "", fmt.Errorf("OIDC session has no Cloud gRPC endpoint")
	}
	route, err := resolveEnrollmentNetwork(ctx, conn, cfg.DirectoryURL)
	if err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	agent := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn)
	var org string
	if route == nil || route.staged == "" {
		org = cachedCloudOrganizationName(auth)
		name, err = enrollmentDeviceName(conn, name, newNameChecker(ctx, auth), org)
		if err != nil {
			return nil, "", err
		}
	}

	rpcCtx := ctx
	if route != nil {
		// The proxy serves until the command returns. Only the agent calls
		// have deadlines, so time at a name prompt does not shorten ACME.
		proxyCtx, stopProxy := context.WithCancel(ctx)
		defer stopProxy()
		rpcCtx, err = prepareOfflineEnrollment(proxyCtx, agent, route.peer, route.staged, cfg.DirectoryURL)
		if err != nil {
			return nil, "", err
		}
		if route.staged != "" {
			// Keep the identity reserved by the installer, and its name.
			if name != "" {
				fmt.Fprintf(os.Stderr, "Completing the identity staged during installation, which keeps its name; --name %q is not used.\n", name)
			}
			cfg, err = cloudenroll.EnrollmentConfig(auth, route.staged, cfg.DirectoryURL)
			if err != nil {
				return nil, "", err
			}
			stagedCtx, cancel := context.WithTimeout(rpcCtx, usbEnrollmentTimeout)
			defer cancel()
			resp, err := agent.StartACMEProvisioning(stagedCtx, &agentpbv2.StartACMEProvisioningRequest{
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

	acmeCtx := rpcCtx
	if route != nil {
		var cancel context.CancelFunc
		acmeCtx, cancel = context.WithTimeout(rpcCtx, usbEnrollmentTimeout)
		defer cancel()
	}
	resp, err := agent.StartACMEProvisioning(acmeCtx, &agentpbv2.StartACMEProvisioningRequest{
		CloudHost: auth.CloudGRPC, DirectoryUrl: cfg.DirectoryURL, DeviceId: cfg.DeviceID,
		EabKeyId: cfg.EABKeyID, EabHmacKey: cfg.EABHMACKey,
	})
	if err != nil {
		cause := fmt.Errorf("device PKI enrollment failed: %w", err)
		if status.Code(err) == codes.Unimplemented {
			cause = errors.New("this agent does not support direct PKI enrollment; update the agent")
		}
		releaseErr := cloudenroll.ReleaseFailedEnrollment(rpcCtx, conn.Conn, tokenCtx, cloudConn, auth, assetID)
		if releaseErr == nil {
			return nil, "", fmt.Errorf("%w\n  Cloud's reservation for this device was released, so its name can be used again", cause)
		}
		return nil, "", reservedEnrollmentError(auth, assetID, fmt.Errorf("Cloud registered asset %s, but %w\n  The device name is still reserved in Cloud: %v", assetID, cause, releaseErr))
	}
	expected, _ := cfg.PrincipalURI()
	if resp.GetPrincipalUri() != expected {
		return nil, "", fmt.Errorf("agent returned an unexpected enrollment identity")
	}
	if route == nil {
		fmt.Printf("Device enrolled (name: %s, identity: %s, asset: %s).\n", name, resp.GetPrincipalUri(), assetID)
	} else {
		enrollmentNetworkFrom(ctx).assetID = assetID
	}
	identity, err := certs.ParseDevicePrincipal(expected)
	return &identity, name, err
}

// reservedEnrollmentError attaches the command that removes the asset Cloud
// reserved for an enrollment the device then failed, for a reservation
// cloudenroll.ReleaseFailedEnrollment could not release. A retry under the same
// name is refused as taken until the asset is removed.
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
