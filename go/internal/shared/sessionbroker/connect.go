package sessionbroker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/operatormesh"
)

// A caller may always replace a live obsolete broker. Only an operation
// that normally prepares a context may start one when there is no owner.
func connectBroker(ctx context.Context, spec Spec, allowStart bool, probe func(context.Context, string) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	if host := embeddedHost.Load(); host != nil && !host.active.Load() {
		return nil, ErrEmbeddedSuspended
	}
	if !configDirOwnershipSafe() {
		return nil, errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	dir, err := brokerDir()
	if err != nil {
		return nil, err
	}
	if allowStart {
		err = ensurePrivateDir(dir)
	} else {
		err = validatePrivateDir(dir)
	}
	if err != nil {
		return nil, err
	}

	timeout := operatormesh.JoinSetupTimeout
	if spec.Operator == nil {
		// Allow the previous owner to close and the new one to verify mTLS,
		// then return control to the normal device dial path.
		timeout = 5*time.Second + upstreamProbeTimeout + healthTimeout
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	socket, state := spec.paths(dir)
	var startup *os.File
	defer func() {
		if startup != nil {
			releaseLock(startup)
			_ = startup.Close()
		}
	}()
	var lastLaunch time.Time
	var replacing bool
	for {
		if spec.Operator != nil {
			if err := operatorRecipeCurrent(spec); err != nil {
				return nil, err
			}
		}
		client, last := probe(wait, dir)
		if last == nil || errors.Is(last, errBrokerBuildUnknown) {
			return client, last
		}

		if !lastLaunch.IsZero() && spec.Operator != nil && errors.Is(last, os.ErrNotExist) {
			// A detached helper can exit before publishing its socket. Retrying
			// the same rejected identity would hide the recovery advice at timeout.
			var failure *operatorStartupFailure
			if errors.As(operatorStartupError(spec, ErrUnavailable), &failure) && failure.failure.ExitReason == "startup_failed" {
				switch failure.failure.Kind {
				case "issuer_chain", "device_pin", "certificate":
					return nil, failure
				}
			}
		}

		var obsolete *obsoleteBroker
		buildChanged := errors.As(last, &obsolete)
		stale := buildChanged || errors.Is(last, errOperatorProtocolChanged) || errors.Is(last, errOperatorCredentialsChanged)
		if startup == nil {
			if !stale && !allowStart {
				// During a handoff the state file briefly disappears. Join an
				// active starter, but leave a genuinely absent broker alone.
				if !errors.Is(last, os.ErrNotExist) {
					return nil, last
				}
				if _, err := os.Stat(socket + ".startup.lock"); err != nil {
					return nil, last
				}
			}
			startup, err = waitOperatorFile(wait, socket+".startup")
			if err != nil {
				return nil, err
			}
			// A concurrent invocation may have replaced the owner while we waited.
			continue
		}

		if stale && !lastLaunch.IsZero() {
			return nil, fmt.Errorf("the replacement Wendy broker still uses incompatible connection details; check the installed Wendy CLI and retry: %w", last)
		}
		if !allowStart && !stale && !replacing {
			return nil, last
		}

		if stale || (!replacing && (lastLaunch.IsZero() || time.Since(lastLaunch) >= time.Second)) {
			owner, free, err := acquireIdentityLock(socket)
			if err != nil {
				return nil, err
			}
			if free {
				if stale && allowStart {
					// A crashed owner may leave a complete but obsolete publication.
					_ = os.Remove(state)
				}
				releaseLock(owner)
				_ = owner.Close()
			}
			if free && !allowStart && !replacing {
				return nil, last
			}
			if stale && !free {
				if buildChanged && spec.Operator == nil {
					spec = obsolete.spec
					spec.ParentPID = os.Getpid()
				}
				replacing = true
			}
			if free || replacing {
				if err := launchBroker(wait, socket, state, &spec, replacing); err != nil {
					return nil, err
				}
				lastLaunch = time.Now()
			}
		}

		select {
		case <-wait.Done():
			if wait.Err() == context.Canceled {
				return nil, wait.Err()
			}
			if spec.Operator == nil {
				return nil, wait.Err()
			}
			cause := errors.Join(wait.Err(), last)
			if errors.Is(last, os.ErrNotExist) {
				cause = errOperatorJoinPending
			}
			return nil, operatorStartupError(spec, cause)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func replacementPath(state string, id uuid.UUID) string {
	return state + ".replace-" + id.String() + ".json"
}

func launchBroker(ctx context.Context, socket, state string, spec *Spec, replacing bool) (err error) {
	if replacing {
		id, genErr := uuid.NewRandom()
		if genErr != nil {
			return genErr
		}
		spec.ReplacementID = id
		ticket := replacementPath(state, id)
		// Atomically withdraw this publication. InvalidateAll also removes
		// pending tickets, so a queued helper cannot revive a revoked session.
		if err := os.Rename(state, ticket); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				_ = os.Remove(ticket)
			}
		}()
		if host := embeddedHost.Load(); host != nil {
			if err := host.drainForReplacement(ctx, spec.Key); err != nil {
				return err
			}
		}
	}
	if spec.Operator != nil {
		// Explicit disconnect can publish stop intent while we wait for startup.
		intent, err := waitOperatorFile(ctx, socket+".intent")
		if err != nil {
			return err
		}
		defer func() { releaseLock(intent); _ = intent.Close() }()
		if err := operatorRecipeCurrent(*spec); err != nil {
			return err
		}
		generation, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		spec.DiagnosticGeneration = generation.String()
		return launchOperatorBroker(*spec)
	}
	return startSpec(*spec)
}
