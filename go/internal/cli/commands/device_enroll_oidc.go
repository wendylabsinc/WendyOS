package commands

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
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
	cfg, err := enrollflow.PrepareACME(ctx, conn, auth, directoryURL)
	if err != nil {
		return nil, "", err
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
		org = agentdial.CachedCloudOrganizationName(auth)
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

	var opts enrollflow.ProvisionOptions
	if route != nil {
		opts.Timeout = usbEnrollmentTimeout
	}
	opts.HardwareError = func(err error) { fmt.Fprintf(os.Stderr, "Warning: %v; enrolling without hardware details.\n", err) }
	opts.Reserved = reservedEnrollmentError
	opts.Reserve = func(name *string, mint func(string) error) error {
		fmt.Printf("Enrolling %s with PKI...\n", *name)
		retry := nameRetry{interactive: isInteractiveTerminal(), noTTYHint: noTTYHintEnroll, validate: validateHostnameArg, maxLen: maxHostnameLen, org: org}
		err := retryTakenDeviceName(name, retry, mint)
		if errors.Is(err, tui.ErrCancelled) {
			return ErrUserCancelled
		}
		return err
	}
	opts.Completed = func(name, principal, assetID string) {
		if route == nil {
			fmt.Printf("Device enrolled (name: %s, identity: %s, asset: %s).\n", name, principal, assetID)
		} else {
			enrollmentNetworkFrom(ctx).assetID = assetID
		}
	}
	return enrollflow.Provision(ctx, rpcCtx, conn, auth, name, cfg, cloudaccess.EnsureCloudAccessToken, opts)
}

// reservedEnrollmentError attaches the command that removes the asset Cloud
// reserved for an enrollment the device then failed. The EAB is single-use and
// gone with this process, so the reservation cannot be resumed, and a retry
// under the same name is refused as taken until the asset is removed.
func reservedEnrollmentError(auth *config.AuthConfig, assetID string, err error) error {
	return withNextSteps(err, "Remove the reserved asset before enrolling again: wendy cloud device unenroll --device "+agentdial.ShellQuoteArg(reservedAssetSelector(auth, assetID)))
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
