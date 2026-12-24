// Package enrollflow implements shared setup and reset operations on explicit
// sessions. Callers own account choice, persistence and user confirmation.
package enrollflow

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TCP enrollment closes the plaintext listener. Use the selected account and
// the identity returned by enrollment, never the global account or a new picker.
// The caller owns the returned connection; the original remains caller-owned.
func Reconnect(ctx context.Context, prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, organization string, pins func() certs.PinChecker) (*grpcclient.AgentConnection, error) {
	if prior == nil || auth == nil || len(auth.Certificates) == 0 || identity == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() || organization == "" || (prior.Addr != "" && pins == nil) {
		return nil, certs.ErrExpectedDeviceIdentity
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	next := prior
	if prior.Addr != "" {
		host, portText, err := net.SplitHostPort(prior.Addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port >= 65535 {
			return nil, errors.New("invalid enrollment endpoint port")
		}
		if !prior.IsMTLS {
			port++
		}
		next, err = grpcclient.ConnectWithTLSExpecting(ctx, net.JoinHostPort(host, strconv.Itoa(port)), &auth.Certificates[0], pins(), identity)
		if err != nil {
			return nil, err
		}
		next.SimulatorName = prior.SimulatorName
		next.DevicePinKey = prior.DevicePinKey
	}
	// Unix sockets and existing authenticated transports keep their connection.
	closeFailed := func() {
		if next != prior {
			next.Close()
		}
	}
	var err error
	for {
		var enrolled *enrollment.Status
		enrolled, err = enrollment.Read(ctx, next.Conn, nil)
		if err == nil {
			if !enrolled.Enrolled || enrolled.OrganizationID != organization {
				err = errors.New("the device did not confirm enrollment in the selected organization")
				break
			}
			return next, nil
		}
		if mismatch, ok := next.IdentityMismatch(); ok {
			err = mismatch
			break
		}
		if mismatch, ok := next.PinMismatch(); ok {
			err = mismatch
			break
		}
		if ctx.Err() != nil || (status.Code(err) != codes.Unavailable && status.Code(err) != codes.DeadlineExceeded) {
			break
		}
		select {
		case <-ctx.Done():
			closeFailed()
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	closeFailed()
	return nil, err
}
