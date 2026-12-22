package commands

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// expiredLoginRenewalAttempted limits renewal to one attempt per invocation, as
// clockSkewSyncAttempted does for time proofs: each one spends the session's
// rotating refresh token.
var expiredLoginRenewalAttempted bool

// renewExpiredLoginFn is indirected so recovery tests do not reach the network
// or the stored credentials.
var renewExpiredLoginFn = renewExpiredLogin

func renewExpiredLogin(ctx context.Context, login *agentdial.ExpiredLogin) error {
	return cloudaccess.RenewExpiredLogin(ctx, login.Identity, refreshCertsForAuthFn)
}

func renewConnectionLogin(ctx context.Context, cert config.CertificateInfo) error {
	return cloudaccess.RenewConnectionLogin(ctx, cert, refreshCertsForAuthFn)
}

// renewExpiredLoginAndRetry renews the login a device refused as expired and
// retries the same endpoint once. retried reports whether that retry ran;
// without it the outcome is cause, whose message names the next step.
func renewExpiredLoginAndRetry(ctx context.Context, login *agentdial.ExpiredLogin, cause error, retry func() (*grpcclient.AgentConnection, error)) (conn *grpcclient.AgentConnection, err error, retried bool) {
	if !login.Renewable || expiredLoginRenewalAttempted {
		return nil, cause, false
	}
	expiredLoginRenewalAttempted = true
	fmt.Fprintf(os.Stderr, "%s Renewing it...\n", login.Message())
	if err := renewExpiredLoginFn(ctx, login); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err(), false
		}
		fmt.Fprintf(os.Stderr, "Could not renew the login: %s\n", tui.StripControl(err.Error()))
		return nil, cause, false
	}
	conn, err = retry()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Login renewed, but the connection retry failed.")
		return nil, err, true
	}
	fmt.Fprintln(os.Stderr, "Login renewed. Connected.")
	return conn, nil, true
}
