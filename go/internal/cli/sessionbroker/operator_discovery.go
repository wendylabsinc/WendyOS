package sessionbroker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// PrepareOperatorAutomatic joins with native neighbour discovery over LAN and BLE.
func PrepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo) (*grpcclient.AgentConnection, error) {
	return prepareOperatorAutomatic(ctx, certificate, false)
}

// EnableOperatorAutomatic retains an explicitly enabled router independently of
// ordinary command leases. Passive cold discovery alone may still expire idle.
func EnableOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo) (*grpcclient.AgentConnection, error) {
	conn, err := prepareOperatorAutomatic(ctx, certificate, true)
	// Contention on the discovery or startup lock can exhaust the caller's
	// wait before it reaches the broker socket probe.
	var failure *operatorStartupFailure
	if errors.As(err, &failure) {
		if failure.failure.Kind == "no_local_carrier" {
			return nil, ErrNoReadyCarrier
		}
		return nil, err
	}
	if err == context.DeadlineExceeded || errors.Is(err, errOperatorJoinPending) {
		return nil, ErrNoReadyCarrier
	}
	if err != nil {
		return nil, err
	}
	if conn.OperatorCarriers == nil {
		// An already-running older broker reports authenticated links in topology,
		// but cannot attest to discovery on an idle local interface.
		view, err := readOperatorTopology(ctx, conn)
		if err != nil {
			conn.Close()
			return nil, err
		}
		for _, link := range view.Peers {
			if name := link.GetTransport(); name != "" {
				conn.OperatorCarriers = append(conn.OperatorCarriers, name)
			}
		}
		slices.Sort(conn.OperatorCarriers)
		conn.OperatorCarriers = slices.Compact(conn.OperatorCarriers)
	}
	if len(conn.OperatorCarriers) == 0 {
		conn.Close()
		return nil, ErrNoReadyCarrier
	}
	return conn, nil
}
func prepareOperatorAutomatic(ctx context.Context, certificate config.CertificateInfo, enabled bool) (*grpcclient.AgentConnection, error) {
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
	recipe := OperatorSpec{Version: 2, Principal: operator.Principal(), Enabled: enabled}
	path := operatorRecipePath(directory, recipe.Principal)
	var lock *os.File
	for lock == nil {
		if enabled {
			// An ongoing passive discovery can own both startup locks until a
			// peer arrives. Promote its existing intent under the same lock as
			// disconnect, so the owner can publish its ready local carriers.
			reused, err := enableExistingOperator(ctx, socket, path, recipe)
			if err != nil {
				return nil, err
			}
			if reused {
				spec, err := operatorSpec(recipe, certificate)
				if err != nil {
					return nil, err
				}
				return connectOrStartOperator(ctx, spec, &certificate)
			}
		}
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
	if enabled {
		return prepareOperatorRecipe(ctx, certificate, recipe, true)
	}
	if recipe, err := readOperatorRecipe(path); err == nil {
		if recipe.Disconnected {
			return nil, errOperatorDisconnected
		}
		return prepareOperatorRecipe(ctx, certificate, recipe, false)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// The detached broker creates its own signed origin before discovering any
	// first hop. Ordinary bounded LAN/BLE candidates then establish verified TLS.
	return prepareOperatorRecipe(ctx, certificate, recipe, false)
}

// Only promote an existing, active v2 recipe. Starting fresh, migrating an old
// recipe, and resuming after an explicit stop follow the serialized launch path.
func enableExistingOperator(ctx context.Context, socket, path string, want OperatorSpec) (bool, error) {
	intent, err := lockOperatorFile(ctx, socket+".intent")
	if err != nil {
		return false, err
	}
	defer func() { releaseLock(intent); _ = intent.Close() }()
	existing, migrated, err := readOperatorRecipeRecord(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if migrated || !sameOperatorRecipe(existing, want) {
		return false, nil
	}
	if existing.Enabled {
		return true, nil
	}
	data, err := json.Marshal(want)
	if err != nil {
		return false, err
	}
	return true, writePrivateFile(path, data)
}
