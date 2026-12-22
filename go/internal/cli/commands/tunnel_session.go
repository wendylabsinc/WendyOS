package commands

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// TunnelSession owns authorization transports for one foreground account
// scope. It shares authorization and authenticated device channels. Calls and
// streams remain independent; closing one caller only releases its reference.
// Call SetActive(false) before changing accounts and on background/shutdown.
type TunnelSession struct {
	mu      sync.Mutex
	current *tunnelGeneration
}
type tunnelGeneration struct {
	mu      sync.Mutex
	closed  bool
	entries map[[32]byte]*tunnelAuthorization
	devices agentroute.Scope

	tcpFeatures map[string]*cloudTCPFeatures
}
type tunnelContextKey struct{}
type tunnelAuthorization struct {
	conn     *grpc.ClientConn
	verifier *cloudrelay.Verifier
	sign     func([]byte) ([]byte, error)
}

func (s *TunnelSession) SetActive(active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if active {
		if s.current == nil {
			s.current = &tunnelGeneration{entries: make(map[[32]byte]*tunnelAuthorization)}
		}
		return
	}
	if g := s.current; g != nil {
		g.mu.Lock()
		g.closed = true
		for _, entry := range g.entries {
			entry.conn.Close()
		}
		g.entries = nil
		g.tcpFeatures = nil
		g.mu.Unlock()
		g.devices.Close()
		s.current = nil
	}
}

// Context captures the current generation. Old handles cannot acquire a new
// account's transport even after the session is resumed.
func (s *TunnelSession) Context(ctx context.Context) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.current
	if g == nil {
		g = &tunnelGeneration{closed: true}
	}
	return context.WithValue(ctx, tunnelContextKey{}, g)
}
func carryTunnelSession(ctx, source context.Context) context.Context {
	if pin, ok := source.Value(cloudaccess.AppTunnelIdentityKey{}).(cloudaccess.AppTunnelIdentity); ok {
		ctx = context.WithValue(ctx, cloudaccess.AppTunnelIdentityKey{}, pin)
	}
	if g, ok := source.Value(tunnelContextKey{}).(*tunnelGeneration); ok {
		return context.WithValue(ctx, tunnelContextKey{}, g)
	}
	return ctx
}

func newTunnelAuthorization(auth *config.AuthConfig, issuer string) (*tunnelAuthorization, error) {
	snapshot := *auth
	snapshot.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	auth = &snapshot
	sign, err := tunnelPrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	conn, err := dialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	return &tunnelAuthorization{conn: conn, verifier: &cloudrelay.Verifier{Issuer: issuer}, sign: sign}, nil
}
func tunnelAuthorizationFor(ctx context.Context, auth *config.AuthConfig) (*tunnelAuthorization, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	issuer, err := cloudrelay.Issuer(auth.CloudGRPC, os.Getenv("WENDY_CLOUD_GRANT_ISSUER"))
	if err != nil {
		return nil, nil, err
	}
	g, _ := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	if g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.closed {
			return nil, nil, context.Canceled
		}
	}
	// Hash the full credential snapshot (never log it). Endpoint, tenant,
	// certificate, token and issuer changes cannot reuse an old transport.
	encoded, err := json.Marshal(struct {
		Auth   *config.AuthConfig
		Issuer string
	}{auth, issuer})
	if err != nil {
		return nil, nil, err
	}
	key := sha256.Sum256(encoded)
	clear(encoded)
	// File overrides may change without their paths changing; don't cache them.
	cache := g != nil && os.Getenv("WENDY_TUNNEL_SIGNING_CERT") == "" && os.Getenv("WENDY_TUNNEL_SIGNING_KEY") == ""
	if cache {
		if entry := g.entries[key]; entry != nil {
			// A connection that failed to reconnect refuses requests until its
			// backoff expires, up to two minutes after Cloud is reachable
			// again. Replace it so this dial tries now, as an unshared one would.
			if entry.conn.GetState() != connectivity.TransientFailure {
				return entry, func() {}, nil
			}
			entry.conn.Close()
			delete(g.entries, key)
		}
	}
	entry, err := newTunnelAuthorization(auth, issuer)
	if err != nil {
		return nil, nil, err
	}
	// Bound retained resources without evicting a transport used by another dial.
	if cache && len(g.entries) < 4 {
		g.entries[key] = entry
		return entry, func() {}, nil
	}
	return entry, func() { entry.conn.Close() }, nil
}

func openAuthorizedTunnel(ctx context.Context, auth *config.AuthConfig, assetID, service string, flow cloudTCPFlow) (net.Conn, error) {
	// Held connections and forwards redial with the login they captured. Sign
	// with the login on disk now, renewed where possible, never an expired one.
	auth, err := currentCloudLogin(ctx, auth)
	if err != nil {
		return nil, err
	}
	entry, release, err := tunnelAuthorizationFor(ctx, auth)
	if err != nil {
		return nil, err
	}
	defer release()
	// Always request a fresh grant; cloudrelay also creates fresh tunnel keys.
	cloudCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	open := cloudrelay.OpenTCP
	switch {
	case flow.Mux:
		open = cloudrelay.OpenRawTCP
	case flow.HalfClose:
		open = cloudrelay.OpenTCPWithHalfClose
	}
	return open(ctx, cloudCtx, entry.conn, entry.verifier, assetID, service, entry.sign)
}

// currentCloudLogin returns held as it is on disk now, renewed where possible.
// Any failure that leaves an expired leaf reads as one sentence, one step.
func currentCloudLogin(ctx context.Context, held *config.AuthConfig) (*config.AuthConfig, error) {
	current := *held
	if err := prepareDefaultCloudCertificate(ctx, &current); err != nil {
		if errors.Is(err, cloudaccess.ErrCertExpired) || leafExpired(current.Certificates) {
			return nil, fmt.Errorf("%w; run 'wendy auth login' to sign in again", cloudaccess.ErrCertExpired)
		}
		return nil, err
	}
	return &current, nil
}

func leafExpired(certificates []config.CertificateInfo) bool {
	if len(certificates) == 0 {
		return false
	}
	notAfter, err := cloudaccess.LeafNotAfterFn(certificates[0].PemCertificate)
	return err == nil && cloudaccess.TimeNowFn().After(notAfter)
}

// errHeldSignInExpired stops a held connection's redial: its device mTLS
// presents the leaf captured at connect time, which the device refuses.
var errHeldSignInExpired = errors.New("this connection's sign-in expired; reconnect")
