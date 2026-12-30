package agentroute

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// EnrolledAccount selects a single operator context for a verified LAN dial.
// The host owns login state, renewal and persistence. Never try another
// account if this one is missing credentials or cannot renew.
func EnrolledAccount(ctx context.Context, cfg *config.Config, signedIn func(*config.AuthConfig) bool, renew func(context.Context, *config.AuthConfig) error) (*config.AuthConfig, error) {
	if len(cfg.Auth) == 0 {
		return nil, failure.Wrap(errors.New("sign in to Wendy Cloud to connect to this enrolled device"), failure.AuthenticationRequired, failure.SignIn)
	}
	auth, ok := cfg.ContextByName(cfg.CurrentContext)
	if !ok && len(cfg.Auth) == 1 {
		auth = &cfg.Auth[0]
	}
	if auth == nil {
		return nil, failure.Wrap(errors.New("choose the account for this enrolled device before connecting"), failure.AccountMismatch, failure.ChooseAccount)
	}
	if len(auth.Certificates) == 0 {
		if !signedIn(auth) {
			return nil, failure.Wrap(errors.New("sign in to Wendy Cloud to connect to this enrolled device"), failure.AuthenticationRequired, failure.SignIn)
		}
		return nil, failure.Wrap(errors.New("this account has no device connection certificate; sign in again with an account in the device's organization"), failure.AuthenticationRequired, failure.SignIn)
	}
	// Renew the selected account before taking the dial's credential snapshot.
	// This also recovers an expired certificate using the saved OAuth session,
	// with token rotation serialized and persisted across app/CLI processes.
	if err := renew(ctx, auth); err != nil {
		return nil, fmt.Errorf("renewing device connection credentials: %w", err)
	}
	return auth, nil
}

// Recording requires an exact match with the current account before even
// consulting its connection cache. No other saved account is considered.
func Recording(ctx context.Context, auth *config.AuthConfig, target cloudsession.Selector,
	lookup, dial func(context.Context, *config.AuthConfig, string) (*grpcclient.AgentConnection, error),
) (*grpcclient.AgentConnection, error) {
	if !target.Matches(auth) {
		return nil, failure.Wrap(errors.New("this recording device is outside the current Cloud organization"), failure.AccountMismatch, failure.ChooseAccount)
	}
	if conn, err := lookup(ctx, auth, target.String()); conn != nil || err != nil {
		return conn, err
	}
	return dial(ctx, auth, target.AssetKey())
}
