package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectports"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var hostPortPolicy = projectports.Policy{
	Notice: func(holder string, port int) {
		cliNotice("Notice: app %s also listens on port %d; if both use the device's network, this deploy will be refused.", holder, port)
	},
}

func preflightHostPorts(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig) error {
	err := hostPortPolicy.PreflightHostPorts(ctx, conn, cfg)
	var clash *projectports.Conflict
	if errors.As(err, &clash) {
		return withNextSteps(commandErrorf(errProjectTargetMismatch, "%s", clash.Error()),
			"Stop it: wendy device apps stop "+clash.Holder,
			"Or change this app's port in wendy.json.")
	}
	return err
}

// deviceRefusalOr reports a failed create or start. The device's own refusal,
// such as a port another app holds, is shown as the device worded it.
func deviceRefusalOr(err error, what string) error {
	// status.FromError on a wrapped RPC includes the wrapper and transport
	// prefix. Preserve only the original device message in the CLI diagnosis.
	var rpc interface{ GRPCStatus() *status.Status }
	if errors.As(err, &rpc) && rpc.GRPCStatus().Code() == codes.FailedPrecondition {
		st := rpc.GRPCStatus()
		return commandErrorf(errProjectTargetMismatch, "the device refused the app: %s", st.Message())
	}
	return fmt.Errorf("%s: %w", what, err)
}
