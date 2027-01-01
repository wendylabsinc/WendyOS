package sessionbroker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// checkFailure retains the last live observation if the broker responded but
// couldn't provide a ready carrier. Before publication we use operatorStartupFailure.
type checkFailure struct {
	cause  error
	checks carrierChecks
}

func (e *checkFailure) Error() string { return e.cause.Error() }
func (e *checkFailure) Unwrap() error { return e.cause }

// OperatorCarrierChecks exposes only local carrier names and bounded reason
// codes from the failed attempt.
func OperatorCarrierChecks(err error) (pending, unavailable []string, reasons map[string]string) {
	var live *checkFailure
	var startup *operatorStartupFailure
	switch {
	case errors.As(err, &live):
		return live.checks.Pending, live.checks.Unavailable, live.checks.Reasons
	case errors.As(err, &startup):
		return startup.failure.Pending, startup.failure.Unavailable, startup.failure.Reasons
	}
	return nil, nil, nil
}

// PrepareOperatorAutomatic resumes native neighbour discovery for an enabled profile.
func PrepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo) (*grpcclient.AgentConnection, error) {
	return prepareOperatorAutomatic(ctx, certificate, nil)
}

// EnableOperatorAutomatic retains a successful start until disconnect.
// A deadline or a completed scan with no carriers withdraws this attempt.
func EnableOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo, onCleanup func(error)) (*grpcclient.AgentConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, operatormesh.JoinSetupTimeout)
	defer cancel()
	var attempt operatorConnectAttempt
	conn, err := prepareOperatorAutomatic(ctx, certificate, &attempt)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// Keep the generation-scoped carrier diagnosis returned by connectBroker
		// so cleanup does not discard its recovery classification.
		var startup *operatorStartupFailure
		if errors.As(err, &startup) {
			err = errors.Join(ErrCarrierStartupTimeout, err)
		} else {
			err = ErrCarrierStartupTimeout
		}
	case errors.Is(ctx.Err(), context.Canceled) && attempt.spec.Operator != nil:
		err = context.Canceled
	case err != nil:
		return nil, err
	case len(conn.OperatorCarriers) == 0:
		err = ErrNoReadyCarrier
	default:
		return conn, nil
	}
	if attempt.checks != nil && (errors.Is(err, ErrNoReadyCarrier) || errors.Is(err, ErrCarrierStartupTimeout)) {
		err = &checkFailure{cause: err, checks: *attempt.checks}
	}
	if onCleanup != nil {
		onCleanup(err)
	}
	if conn != nil {
		conn.Close()
	}
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	return nil, attempt.abort(cleanup, err)
}

func prepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo, attempt *operatorConnectAttempt) (*grpcclient.AgentConnection, error) {
	operator, err := operatorPrincipal(certificate)
	if err != nil {
		return nil, err
	}
	if !configDirOwnershipSafe() {
		return nil, errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	directory, err := configDir()
	if err != nil {
		return nil, err
	}
	recipe := OperatorSpec{Version: 2, Principal: operator.Principal()}
	path := operatorRecipePath(directory, recipe.Principal)
	if attempt == nil {
		recipe, err := readEnabledOperatorRecipe(path)
		if err != nil {
			return nil, err
		}
		return prepareOperatorRecipe(ctx, certificate, recipe)
	}
	brokerDirectory, err := brokerDir()
	if err != nil {
		return nil, err
	}
	if err := ensurePrivateDir(brokerDirectory); err != nil {
		return nil, err
	}
	socket, _ := paths(brokerDirectory, operatorKey(recipe.Principal), certs.WendyIdentity{})
	if err := attempt.enable(ctx, path, socket, recipe, certificate); err != nil {
		return nil, err
	}
	return connectBroker(ctx, attempt.spec, true, func(ctx context.Context, dir string) (*grpcclient.AgentConnection, error) {
		client, err := connectOperatorProxy(ctx, dir, attempt.spec, &certificate)
		if err == nil {
			attempt.checks = &carrierChecks{Pending: client.PendingCarriers, Unavailable: client.UnavailableCarriers, Reasons: client.CarrierReasons}
		}
		if err == nil && client.OperatorCarriers == nil {
			client.Close()
			return nil, errors.New("Wendy Net is still checking its local connections")
		}
		return client, err
	})
}

// The latest explicit connect owns cleanup. Multiple clients can still
// share the same enabled broker.
type operatorConnectAttempt struct {
	path, socket string
	checks       *carrierChecks
	spec         Spec
}

func (a *operatorConnectAttempt) enable(ctx context.Context, path, socket string, recipe OperatorSpec, certificate config.CertificateInfo) error {
	intent, err := waitOperatorFile(ctx, socket+".intent")
	if err != nil {
		return err
	}
	defer func() { releaseLock(intent); _ = intent.Close() }()
	existing, err := readOperatorRecipe(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	fresh := os.IsNotExist(err)
	if !fresh && (existing.Version != recipe.Version || existing.Principal != recipe.Principal) {
		return errors.New("saved Wendy Net settings do not match this sign-in profile")
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	if existing.Disconnected {
		// A previous disconnect may have failed to drain the old owner.
		owner, free, err := acquireIdentityLock(socket)
		if err != nil {
			return err
		}
		if !free {
			return errors.New("the previous Wendy Net connection is still closing; wait a few seconds, then run 'wendy net connect' again")
		}
		releaseLock(owner)
		_ = owner.Close()
	}
	recipe.Enabled = true
	recipe.Attempt = id.String()
	recipe.Session = existing.Session
	if existing.Disconnected {
		// Helpers queued before disconnect must never join the resumed session.
		recipe.Session = recipe.Attempt
	}
	spec, err := operatorSpec(recipe, certificate)
	if err != nil {
		return err
	}
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := saveOperatorRecipe(path, recipe); err != nil {
		return err
	}
	a.spec, a.path, a.socket = spec, path, socket
	return nil
}

func (a *operatorConnectAttempt) abort(ctx context.Context, cause error) error {
	if a.spec.Operator == nil {
		return &operatorConnectFailure{cause: cause, message: "This attempt ended before it could start Wendy Net."}
	}
	intent, err := lockOperatorFile(ctx, a.socket+".intent")
	if err == nil {
		defer func() { releaseLock(intent); _ = intent.Close() }()
		var current OperatorSpec
		current, err = readOperatorRecipe(a.path)
		if err == nil {
			if current.Attempt != a.spec.Operator.Attempt {
				return &operatorConnectFailure{cause: cause, message: "Another connection attempt took over.", advice: "Wait for that attempt to finish."}
			}
			err = stopOperator(ctx, a.path, current, a.spec)
		}
	}
	if err != nil {
		return &operatorConnectFailure{cause: cause, message: "Wendy Net could not confirm that it stopped.", advice: "Run 'wendy net disconnect' to finish stopping it."}
	}
	return &operatorConnectFailure{cause: cause, message: "Wendy Net is stopped."}
}
