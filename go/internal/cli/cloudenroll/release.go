package cloudenroll

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// releaseTimeout bounds each half of ReleaseFailedEnrollment.
const releaseTimeout = 10 * time.Second

// ReleaseFailedEnrollment removes the asset MintEAB reserved in Cloud for an
// enrollment the device then failed. The EAB is single-use and gone with the
// caller, so the reservation cannot be resumed, and left in place it holds
// the device name against the retry.
//
// It removes the asset only when the device itself reports that it holds no
// enrollment. That answer is final: the agent serializes it behind an
// enrollment still in flight. A device that cannot be asked, or that enrolled
// although the call failed, keeps its asset, because removing it revokes the
// certificate the device may hold. The error says why nothing was released.
//
// Both calls outlive a cancelled caller: interrupting an enrollment is one way
// to reach this. agentCtx and cloudCtx carry the metadata the caller's own
// calls to the device and to Cloud used.
func ReleaseFailedEnrollment(agentCtx context.Context, agentConn grpc.ClientConnInterface, cloudCtx context.Context, cloudConn grpc.ClientConnInterface, auth *config.AuthConfig, assetID string) error {
	agentCtx, cancelAgent := context.WithTimeout(context.WithoutCancel(agentCtx), releaseTimeout)
	defer cancelAgent()
	state, err := agentpbv2.NewWendyProvisioningServiceClient(agentConn).IsProvisioned(agentCtx, &agentpbv2.IsProvisionedRequest{})
	if err != nil {
		return fmt.Errorf("the device did not confirm that it holds no enrollment: %w", err)
	}
	if state.GetNotProvisioned() == nil {
		return errors.New("the device reports that it is enrolled")
	}
	cloudCtx, cancelCloud := context.WithTimeout(context.WithoutCancel(cloudCtx), releaseTimeout)
	defer cancelCloud()
	asset, err := cloudpbv2.NewAssetServiceClient(cloudConn).GetAsset(cloudCtx, &cloudpbv2.GetAssetRequest{Id: assetID})
	if err != nil {
		return fmt.Errorf("reading the reserved asset: %w", err)
	}
	result, err := cloudunenroll.Remove(cloudCtx, cloudConn, auth, asset)
	if err != nil {
		return err
	}
	if !result.AssetDeleted {
		return errors.New("Cloud did not confirm the removal")
	}
	return nil
}
