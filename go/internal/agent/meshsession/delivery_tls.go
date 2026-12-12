package meshsession

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const (
	deliveryMagic       = "WBD1"
	deliverySessionSize = 43 // 32 bytes, unpadded base64url
)

// DeliveryAdmission checks an operator-approved session against the authenticated
// peer leaf and opens only its dedicated build delivery stream.
type DeliveryAdmission func(context.Context, *x509.Certificate, string) (net.Conn, error)

func validDeliverySession(session string) bool {
	if len(session) != deliverySessionSize {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(session)
	return err == nil && len(raw) == 32
}

// ServeCloudDeliveryTLS enables build delivery on the Cloud application listener
// alongside ordinary app traffic. A nil admission function disables delivery.
func (s *Server) ServeCloudDeliveryTLS(ctx context.Context, listener *ApplicationListener, admit DeliveryAdmission) error {
	if listener == nil {
		return errors.New("missing Cloud application listener")
	}
	return s.serveTLSListener(ctx, listener, 8, 2*time.Second, admit)
}

func acceptDelivery(ctx context.Context, secure *tls.Conn, size uint16, admit DeliveryAdmission) (net.Conn, error) {
	if admit == nil || size != deliverySessionSize {
		return nil, ErrDenied
	}
	var id [deliverySessionSize]byte
	if _, err := io.ReadFull(secure, id[:]); err != nil {
		return nil, err
	}
	session := string(id[:])
	chain := secure.ConnectionState().PeerCertificates
	if ctx.Err() != nil || len(chain) == 0 || !validDeliverySession(session) {
		return nil, ErrDenied
	}
	return admit(ctx, chain[0], session)
}

// DialDeliveryTLSWithDialer requests one operator-approved build delivery over
// a Cloud application transport. WBD1 names a session and carries no target port.
func DialDeliveryTLSWithDialer(ctx context.Context, credentials *localmesh.Credentials, peer meshid.Device, session string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	if credentials == nil || dial == nil || !peer.IsValid() || !validDeliverySession(session) {
		return nil, errors.New("invalid TLS build delivery request")
	}
	var hello [6 + deliverySessionSize]byte
	copy(hello[:4], deliveryMagic)
	binary.BigEndian.PutUint16(hello[4:6], deliverySessionSize)
	copy(hello[6:], session)
	address := netip.AddrPortFrom(peer.MeshAddress(), TLSPort)
	conn, err := dialTLSHello(ctx, credentials, peer, address, hello[:], nil, dial)
	if err != nil {
		return nil, err
	}
	return conn, nil
}
