package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type DesktopNearbyCredential = enrollflow.NearbyCredential
type NearbyEnrollmentRejectedError = enrollflow.NearbyEnrollmentRejectedError

func resolveNearbyAccount(ctx context.Context, account, organization string) (*config.AuthConfig, error) {
	auth, err := desktopCloudAuth(account, organization)
	if err != nil {
		return nil, err
	}
	if err = ensureFreshCertificateFn(ctx, auth); err != nil {
		return nil, errors.New("Sign in to the selected organization again")
	}
	if err = validateEnrollmentCertificate(auth); err != nil {
		return nil, err
	}
	return auth, nil
}

func DesktopPrepareNearbyEnrollment(ctx context.Context, account, organization, name string, state *pb.SetupStatusResponse, beforeMint func()) (*DesktopNearbyCredential, error) {
	return enrollflow.PrepareNearby(ctx, account, organization, name, state, beforeMint, resolveNearbyAccount, cloudaccess.EnsureCloudAccessToken)
}

func DesktopCheckNearbyEnrollment(ctx context.Context, credential *DesktopNearbyCredential) (bool, error) {
	auth, err := desktopCloudAuth(credential.Account, credential.Organization)
	if err != nil {
		return false, err
	}
	devices, err := fetchCloudAssetsV2(ctx, auth, true)
	if err != nil {
		return false, err
	}
	for _, device := range devices {
		if enrollflow.Present(device, credential) {
			return true, nil
		}
	}
	return false, nil
}
