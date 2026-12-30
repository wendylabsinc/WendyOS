package backend

import "github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"

type SavedAccountInfo = savedaccount.Choice

func savedAccountInfos() ([]SavedAccountInfo, error) {
	return savedaccount.TenantChoices()
}
