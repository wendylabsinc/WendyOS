package imagebuild

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/localkey"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// RegistryDialerFor is how the CLI reaches the device registry when it is not
// a plain dial of the device's address: the cloud tunnel, or, on a Closed
// device reached with this computer's key, TLS with that key. nil means dial
// the address directly over plain HTTP, as for an Open device.
func (builderHost *Builder) RegistryDialerFor(conn *grpcclient.AgentConnection) (func(context.Context, int) (net.Conn, error), error) {
	if !conn.IsLocalOperator {
		return conn.RegistryDialer, nil
	}
	cfg, err := builderHost.LocalRegistryTLSConfig(conn)
	if err != nil {
		return nil, err
	}
	var keylessHTTP atomic.Bool
	return func(ctx context.Context, port int) (net.Conn, error) {
		dial := func(ctx context.Context) (net.Conn, error) {
			return builderHost.Dial.DeviceLinkDial(ctx, net.JoinHostPort(conn.Host, strconv.Itoa(port)))
		}
		if keylessHTTP.Load() {
			return dial(ctx)
		}
		tlsConn, err := tlsDialerWith(cfg, dial)(ctx)
		var plainReply tls.RecordHeaderError
		if err == nil || !errors.As(err, &plainReply) {
			return tlsConn, err
		}
		// Older agents serve their registry only over plain HTTP while keyless
		// apps are on. Use it only when the verified connection says they are.
		access, accessErr := agentpbv2.NewWendyAccessServiceClient(conn.Conn).GetAccess(ctx, &agentpbv2.GetAccessRequest{})
		if accessErr != nil || !access.GetKeylessApps() {
			return nil, err
		}
		keylessHTTP.Store(true)
		return dial(ctx)
	}, nil
}

// LocalRegistryTLSConfig presents this computer's key (the registry of a
// Closed device admits operator and owner keys) and accepts only the device
// key the gRPC connection verified: the device serves its registry under the
// same self-signed key.
func (builderHost *Builder) LocalRegistryTLSConfig(conn *grpcclient.AgentConnection) (*tls.Config, error) {
	deviceKey := conn.LocalDeviceKey()
	if deviceKey == nil {
		return nil, failuref(ErrRegistryAuth, "the device's key was not verified on this connection; cannot authenticate its registry")
	}
	key, err := builderHost.Dial.LocalOperatorKey()
	if err != nil {
		return nil, failuref(ErrRegistryAuth, "loading this computer's local key: %v", err)
	}
	return localkey.DeviceTLSConfig(key, deviceKey)
}

// tlsDialerWith wraps dial so every connection is upgraded to TLS with cfg
// before use.
func tlsDialerWith(cfg *tls.Config, dial func(context.Context) (net.Conn, error)) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		raw, err := dial(ctx)
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(raw, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, fmt.Errorf("TLS handshake with device registry: %w", err)
		}
		return tlsConn, nil
	}
}
