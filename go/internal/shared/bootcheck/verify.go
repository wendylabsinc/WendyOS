// Package bootcheck adapts host connections and analytics to first-boot verification.
package bootcheck

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/analytics"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func Verify(ctx context.Context, opts onboarding.VerifyOptions, connect func(context.Context, string) (*grpcclient.AgentConnection, error)) (*onboarding.Verification, error) {
	var dial onboarding.Dial
	if connect != nil {
		dial = func(ctx context.Context, addr string) (*onboarding.Connection, error) {
			c, e := connect(ctx, addr)
			if e != nil {
				return nil, e
			}
			return &onboarding.Connection{AgentService: c.AgentService, ProvisioningService: c.ProvisioningService, Close: c.Close}, nil
		}
	}
	out, err := onboarding.Verify(ctx, opts, dial)
	if err == nil && out.Verified {
		analytics.TrackStage(ctx, "device_boot_verified", "wendy install verify", "completed", "", map[string]string{"step": "first_boot", "device_reachable": "true"})
	}
	return out, err
}
