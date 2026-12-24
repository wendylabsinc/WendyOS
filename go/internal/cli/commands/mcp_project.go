package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/project/validation"
)

func validateMCPProject(ctx context.Context, opts validation.Options) (*validation.Result, error) {
	return validation.Check(ctx, opts)
}
