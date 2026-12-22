package commands

import (
	"context"

	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
)

func mcpLoginStarter(ctx context.Context) (wendymcp.LoginSession, error) {
	return wendymcp.StartLogin(ctx)
}
