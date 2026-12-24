package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// The organization name cache lives in config so packages outside commands
// can label organizations too; these keep the commands-side names.

func cacheCloudOrganizationName(endpoint, organization, name string) {
	config.SetOrganizationName(endpoint, organization, name)
}
