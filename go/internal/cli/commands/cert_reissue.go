package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type certificatePersistenceError = cloudaccess.CertificatePersistenceError

var automaticCertReissue = new(cloudaccess.ReissueBudget)

func reissueCurrentCertificate(ctx context.Context, auth *config.AuthConfig) error {
	return automaticCertReissue.Reissue(ctx, auth, refreshDefaultCloudCertificateFn)
}
