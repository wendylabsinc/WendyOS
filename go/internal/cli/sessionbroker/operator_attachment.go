package sessionbroker

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"google.golang.org/grpc"
)

type operatorAttachmentState struct {
	session *operatormesh.Session
	result  <-chan error
}

// operatorAttachment retains context ownership, rather than one particular
// network socket. A disconnected generation is closed before the next reserves
// the same endpoint instance and persists its next authorization revision.
// Existing flows end with their carrier; new operations resolve the current
// generation. No transfer is replayed implicitly across a lost connection.
type operatorAttachment struct {
	mu          sync.RWMutex
	current     *operatorAttachmentState
	directory   string
	spec        Spec
	certificate config.CertificateInfo
}

func configuredOperatorCertificate(spec Spec) (config.CertificateInfo, error) {
	certificate, _, err := configuredOperatorMaterial(spec)
	return certificate, err
}

func configuredOperatorMaterial(spec Spec) (config.CertificateInfo, string, error) {
	cfg, err := loadConfig()
	if err != nil {
		return config.CertificateInfo{}, "", err
	}
	for _, auth := range cfg.Auth {
		for _, candidate := range auth.Certificates {
			operator, err := operatorPrincipal(candidate)
			if err == nil && operator.Principal() == spec.Operator.Principal && certificateFingerprint(candidate) == spec.CertFingerprint {
				return candidate, auth.PKIEndpoint, nil
			}
		}
	}
	return config.CertificateInfo{}, "", errOperatorCredentialsChanged
}

func (a *operatorAttachment) open(ctx context.Context) (*operatorAttachmentState, error) {
	if err := operatorRecipeCurrent(a.spec); err != nil {
		return nil, err
	}
	certificate, pkiEndpoint, err := configuredOperatorMaterial(a.spec)
	if err != nil {
		return nil, err
	}
	// Open reloads the profile trust/pin state and persists a new revision before
	// dialing. Neither an older key snapshot nor an old proof is reused.
	options := operatormesh.Options{StateDirectory: a.directory, Certificate: certificate}
	if pkiEndpoint != "" {
		discovery, cancel := context.WithTimeout(ctx, 2*time.Second)
		options.LiteIssuerChain, _ = operatormesh.LiteIssuers(discovery, a.directory, pkiEndpoint, certificate)
		cancel()
	}
	options.ReportCarrierFailure = operatorCarrierReporter(ctx)
	session, err := openOperatorSession(ctx, options)
	if err != nil {
		return nil, err
	}
	result, err := session.Start(ctx)
	if err != nil {
		session.Close()
		return nil, err
	}
	// A retained broker must keep watching for hardware when started without
	// a peer. Opportunistic target discovery preserves its normal join timeout.
	if a.spec.Operator.Enabled {
		return &operatorAttachmentState{session: session, result: result}, nil
	}
	joining, joined := context.WithTimeout(ctx, operatormesh.JoinSetupTimeout)
	defer joined()
	enabled := a.spec.Operator.Enabled
	err = session.WaitForStartup(joining, func() bool {
		if !enabled {
			latest, err := readOperatorRecipe(operatorRecipePath(a.directory, a.spec.Operator.Principal))
			enabled = err == nil && sameOperatorRecipe(latest, *a.spec.Operator) && latest.Enabled
		}
		return enabled
	})
	if enabled && errors.Is(err, context.DeadlineExceeded) {
		err = ErrCarrierStartupTimeout
	}
	if err != nil {
		session.Close()
		return nil, err
	}
	return &operatorAttachmentState{session: session, result: result}, nil
}

func (a *operatorAttachment) snapshot() (*operatorAttachmentState, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.current == nil {
		return nil, operatorUnavailable(operatorReconnecting, "this computer is reconnecting to Wendy Net; retry shortly")
	}
	return a.current, nil
}

func (a *operatorAttachment) replace(next *operatorAttachmentState) *operatorAttachmentState {
	a.mu.Lock()
	previous := a.current
	a.current = next
	a.mu.Unlock()
	return previous
}

func (a *operatorAttachment) adjacent() (*grpc.ClientConn, meshid.Device, error) {
	current, err := a.snapshot()
	if err != nil {
		return nil, meshid.Device{}, err
	}
	peer, live := current.session.AdjacentPeer()
	if !live {
		return nil, meshid.Device{}, operatorUnavailable(operatorNoPeers, "this computer has no authenticated connections to nearby Wendy Net routers; automatic discovery is reconnecting")
	}
	for _, manifest := range current.session.Snapshot().Devices {
		owner, parseErr := manifest.Peer(peer.Tenant())
		if parseErr == nil && owner == peer && manifest.Platform == "Lite" && manifest.Expires > time.Now().UnixMilli() {
			return nil, peer, nil
		}
	}
	client, err := current.session.AgentConnectionForPeer(context.Background(), peer)
	if err != nil {
		return nil, meshid.Device{}, err
	}
	return client.Conn, peer, nil
}

func (a *operatorAttachment) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	current, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	return current.session.DialContext(ctx, network, address)
}

func (a *operatorAttachment) DialAppTLS(ctx context.Context, peer meshid.Device, port uint16) (net.Conn, error) {
	current, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	return current.session.DialAppTLS(ctx, peer, port)
}

func (a *operatorAttachment) run(ctx context.Context) error {
	defer func() {
		if current := a.replace(nil); current != nil {
			current.session.Close()
		}
	}()
	for {
		current, err := a.snapshot()
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-current.result:
		}
		a.replace(nil)
		current.session.Close()
		for attempt := 0; ; attempt++ {
			if err := operatorRecipeCurrent(a.spec); err != nil {
				return err
			}
			if _, err := configuredOperatorCertificate(a.spec); err != nil {
				return err
			}
			timer := time.NewTimer(min(time.Duration(attempt+1)*time.Second, 5*time.Second))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			next, openErr := a.open(ctx)
			if openErr == nil {
				a.replace(next)
			}
			if ctx.Err() != nil || errors.Is(openErr, errOperatorCredentialsChanged) {
				return openErr
			}
			if _, err := a.snapshot(); err == nil {
				break
			}
		}
	}
}
