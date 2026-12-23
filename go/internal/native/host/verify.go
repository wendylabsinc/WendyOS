package host

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/bootcheck"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// VerifyFirstBoot probes only the requested endpoint, without replacing
// the app's active session or consulting a command-line default.
func VerifyFirstBoot(ctx context.Context, opts onboarding.VerifyOptions) error {
	if os.Getenv("WENDY_AGENT_SOCKET") != "" {
		return errors.New("cannot verify an explicit device while WENDY_AGENT_SOCKET overrides the target")
	}
	opts.Timeout = 15 * time.Second
	report, err := bootcheck.Verify(ctx, opts, transport().MCPDevice)
	if err != nil {
		return err
	}
	if !report.Verified {
		return errors.New(strings.Join(report.Problems, "\n"))
	}
	return nil
}
