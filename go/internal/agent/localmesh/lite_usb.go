package localmesh

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// AttachLiteUSB authenticates the device identity reported over WendyCom before admitting its stream.
func (node *Node) AttachLiteUSB(ctx context.Context, relay meshid.Device, raw net.Conn) error {
	if relay.IsOperator() {
		return errors.New("Lite USB requires a device relay")
	}
	cfg, err := node.Credentials.PeerTLS(relay)
	if err != nil {
		return err
	}
	node.Credentials.ConfigureTLSClient(cfg, StreamALPN)
	secure := tls.Client(raw, cfg)
	setup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := secure.HandshakeContext(setup); err != nil {
		return fmt.Errorf("authenticate Lite USB relay: %w", err)
	}
	if ApplicationProtocol(secure.ConnectionState().NegotiatedProtocol) != StreamALPN {
		return errors.New("Lite USB relay refused the mesh stream protocol")
	}
	return node.AttachStream(WithCarrier(ctx, CarrierLiteUSB), relay, secure, 64)
}
