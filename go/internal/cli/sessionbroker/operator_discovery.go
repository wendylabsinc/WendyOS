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

// PrepareOperatorAutomatic joins with native neighbour discovery over LAN and BLE.
func PrepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo) (*grpcclient.AgentConnection, error) {
	return prepareOperatorAutomatic(ctx, certificate, nil)
}

// EnableOperatorAutomatic retains the router until disconnect. On a startup
// deadline it withdraws this invocation's intent and waits for shutdown.
func EnableOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo, onTimeout func()) (*grpcclient.AgentConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, operatormesh.JoinSetupTimeout)
	defer cancel()
	var attempt operatorConnectAttempt
	conn, err := prepareOperatorAutomatic(ctx, certificate, &attempt)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if onTimeout != nil {
			onTimeout()
		}
		if conn != nil {
			conn.Close()
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return nil, attempt.abort(cleanup)
	}
	if err != nil {
		return nil, err
	}
	if len(conn.OperatorCarriers) == 0 {
		conn.Close()
		return nil, ErrNoReadyCarrier
	}
	return conn, nil
}

func prepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo, attempt *operatorConnectAttempt) (*grpcclient.AgentConnection, error) {
	operator, err := operatorPrincipal(certificate)
	if err != nil {
		return nil, err
	}
	// Own discovery/recipe creation across independent processes, not merely
	// startup after selecting a peer. Concurrent cold callers can see different
	// multicast answers; the first recipe wins and the others reuse that owner.
	if !configDirOwnershipSafe() {
		return nil, errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	directory, err := configDir()
	if err != nil {
		return nil, err
	}
	brokerDirectory, err := brokerDir()
	if err != nil {
		return nil, err
	}
	if err := ensurePrivateDir(brokerDirectory); err != nil {
		return nil, err
	}
	socket, _ := paths(brokerDirectory, operatorKey(operator.Principal()), certs.WendyIdentity{})
	recipe := OperatorSpec{Version: 2, Principal: operator.Principal()}
	path := operatorRecipePath(directory, recipe.Principal)
	if attempt != nil {
		if err := attempt.enable(ctx, path, socket, recipe, certificate); err != nil {
			return nil, err
		}
		return connectBroker(ctx, attempt.spec, true, func(ctx context.Context, dir string) (*grpcclient.AgentConnection, error) {
			client, err := connectOperatorProxy(ctx, dir, attempt.spec, &certificate)
			if err == nil && client.OperatorCarriers == nil {
				client.Close()
				return nil, errors.New("Wendy Net is still checking its local connections")
			}
			return client, err
		})
	}
	var lock *os.File
	for lock == nil {
		file, acquired, err := acquireIdentityLock(socket + ".discovery")
		if err != nil {
			return nil, err
		}
		if acquired {
			lock = file
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer func() { releaseLock(lock); _ = lock.Close() }()
	if recipe, err := readOperatorRecipe(path); err == nil {
		if recipe.Disconnected {
			return nil, errOperatorDisconnected
		}
		return prepareOperatorRecipe(ctx, certificate, recipe)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// The detached broker creates its own signed origin before discovering any
	// first hop. Ordinary bounded LAN/BLE candidates then establish verified TLS.
	return prepareOperatorRecipe(ctx, certificate, recipe)
}

// The latest explicit connect owns timeout cleanup. Multiple clients can still
// share the same broker and an explicit connect can promote passive discovery.
type operatorConnectAttempt struct {
	path, socket string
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

func (a *operatorConnectAttempt) abort(ctx context.Context) error {
	if a.spec.Operator == nil {
		return &operatorConnectTimeout{message: "This attempt ended before it could start Wendy Net."}
	}
	intent, err := lockOperatorFile(ctx, a.socket+".intent")
	if err == nil {
		defer func() { releaseLock(intent); _ = intent.Close() }()
		var current OperatorSpec
		current, err = readOperatorRecipe(a.path)
		if err == nil {
			if current.Attempt != a.spec.Operator.Attempt {
				return &operatorConnectTimeout{message: "Another connection attempt took over.", superseded: true}
			}
			err = stopOperator(ctx, a.path, current, a.spec)
		}
	}
	if err != nil {
		return &operatorConnectTimeout{message: "Wendy Net could not confirm that it stopped.", cleanupErr: err}
	}
	return &operatorConnectTimeout{message: "Wendy Net is stopped."}
}
