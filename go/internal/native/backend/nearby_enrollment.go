package backend

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"time"

	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func resolveNearbyAccount(ctx context.Context, account, organization string) (*config.AuthConfig, error) {
	auth, err := cloudsession.LoadAccount(account, organization)
	if err != nil {
		return nil, err
	}
	if err = cloudaccess.EnsureFreshCertificate(ctx, auth); err != nil {
		return nil, errors.New("Sign in to the selected organization again")
	}
	if err = enrollflow.ValidateCertificate(auth, time.Now(), cloudaccess.ErrCertExpired); err != nil {
		return nil, err
	}
	return auth, nil
}

func prepareNearbyEnrollment(ctx context.Context, account, organization, name string, state *pb.SetupStatusResponse, beforeMint func()) (*enrollflow.NearbyCredential, error) {
	return enrollflow.PrepareNearby(ctx, account, organization, name, state, beforeMint, resolveNearbyAccount, savedAccounts().Refresh)
}

func checkNearbyEnrollment(ctx context.Context, credential *enrollflow.NearbyCredential) (bool, error) {
	auth, err := cloudsession.LoadAccount(credential.Account, credential.Organization)
	if err != nil {
		return false, err
	}
	devices, err := savedAccounts().Assets(ctx, auth, true)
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
