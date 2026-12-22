package commands

import (
	"github.com/wendylabsinc/wendy/go/fleet"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func desktopCloudAuth(account, organization string) (*config.AuthConfig, error) {
	return cloudsession.LoadAccount(account, organization)
}

func AccountFleet() fleet.Client {
	return accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}.Fleet()
}
