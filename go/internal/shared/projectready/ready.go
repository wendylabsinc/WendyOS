// Package projectready checks deployed application state and resolves endpoints for detached and attached runs.
package projectready

import (
	"context"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// AfterStart reports a detached deployment once the agent acknowledges
// startup. Pass observed only when following an already-running container,
// so earlier restarts do not count against this deployment. The caller owns
// the start stream and should drain it during the wait.
//
// A failed readiness check returns both a receipt and an error. Cancellation
// leaves the app running and returns a zero receipt. No hooks are executed.
func AfterStart(ctx context.Context, conn *grpcclient.AgentConnection, req deploy.Request, appID string, observed *agentpb.AppContainer, configs ...*appconfig.AppConfig) (deploy.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return deploy.Receipt{}, err
	}
	if conn == nil {
		return deploy.Receipt{}, fmt.Errorf("missing deployment connection")
	}
	routes := HostRoutes()
	if req.WaitReady {
		if len(configs) != 1 || configs[0] == nil || configs[0].AppID == "" || configs[0].AppID != appID {
			return deploy.Receipt{}, fmt.Errorf("readiness requires one matching application configuration")
		}
		if observed != nil && !strings.EqualFold(observed.GetAppName(), appID) {
			return deploy.Receipt{}, fmt.Errorf("readiness baseline belongs to another application")
		}
		outcome := routes.Wait(ctx, conn, configs[0], WaitOptions{Timeout: req.ReadinessTimeout, Baseline: observed.GetFailureCount()})
		if outcome.Status == "" {
			return deploy.Receipt{}, outcome.Err
		}
		return outcome.Receipt(), outcome.Err
	}
	var warn func(error)
	if req.Progress != nil {
		warn = func(err error) {
			fmt.Fprintf(req.Progress, "App started, but its URL could not be determined: %v\n", err)
		}
	}
	result, _ := routes.Started(ctx, conn, appID, warn, configs...)
	if err := ctx.Err(); err != nil {
		return deploy.Receipt{}, err
	}
	return result.Receipt()
}
