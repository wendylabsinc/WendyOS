package cloudrelay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/protobuf/proto"
)

type directPath struct {
	transport  *quic.Transport
	socket     *net.UDPConn
	connection *quic.Conn
	stream     *quic.Stream
}

func (p *directPath) close() {
	if p.connection != nil {
		_ = p.connection.CloseWithError(0, "tunnel closed")
	}
	_ = p.transport.Close()
	_ = p.socket.Close()
}

type directFrames struct {
	stream io.ReadWriteCloser
}

func (f *directFrames) send(frame *pb.TunnelFrame) error {
	wire, err := proto.MarshalOptions{Deterministic: true}.MarshalAppend(make([]byte, 4, 4+proto.Size(frame)), frame)
	if err != nil {
		return err
	}
	binary.BigEndian.PutUint32(wire[:4], uint32(len(wire)-4))
	_, err = f.stream.Write(wire)
	return err
}

func (f *directFrames) recv() (*pb.TunnelFrame, error) {
	var size [4]byte
	if _, err := io.ReadFull(f.stream, size[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > 65540 {
		return nil, fmt.Errorf("invalid direct tunnel frame length")
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(f.stream, raw); err != nil {
		return nil, err
	}
	frame := new(pb.TunnelFrame)
	if err := proto.Unmarshal(raw, frame); err != nil {
		return nil, err
	}
	if len(frame.ProtoReflect().GetUnknown()) != 0 || len(frame.GetDatagram().ProtoReflect().GetUnknown()) != 0 {
		return nil, fmt.Errorf("unexpected fields in direct tunnel frame")
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(frame)
	if err != nil || !bytes.Equal(encoded, raw) {
		return nil, fmt.Errorf("noncanonical direct tunnel frame")
	}
	return frame, nil
}

func (a *directAttempt) openQUIC(ctx context.Context, socket *net.UDPConn, peer netip.AddrPort) (*directPath, []byte) {
	server := a.role == "agent"
	tlsConfig, err := a.directTLS(server)
	if err != nil {
		return nil, nil
	}
	conf := &quic.Config{
		Versions: []quic.Version{quic.Version1}, MaxIncomingStreams: -1,
		MaxIncomingUniStreams: -1, KeepAlivePeriod: 15 * time.Second,
	}
	p := &directPath{
		transport: &quic.Transport{Conn: &directPeerSocket{PacketConn: socket, socket: socket, peer: peer}},
		socket:    socket,
	}
	ready := false
	defer func() {
		if !ready {
			p.close()
		}
	}()
	var listener *quic.Listener
	if server {
		conf.MaxIncomingStreams = 1
		listener, err = p.transport.Listen(tlsConfig, conf)
		if err != nil {
			return nil, nil
		}
		defer listener.Close()
	}
	punchCtx, stopPunch := context.WithCancel(ctx)
	defer stopPunch()
	if err := sendPunch(socket, peer); err != nil {
		return nil, nil
	}
	go repeatPunch(punchCtx, socket, peer)

	if server {
		p.connection, err = listener.Accept(ctx)
		if err == nil {
			p.stream, err = p.connection.AcceptStream(ctx)
		}
	} else {
		p.connection, err = p.transport.Dial(ctx, net.UDPAddrFromAddrPort(peer), tlsConfig, conf)
		if err == nil {
			p.stream, err = p.connection.OpenStreamSync(ctx)
		}
	}
	if err != nil {
		return nil, nil
	}

	marker := append(append([]byte{1}, a.start.AttemptId...), a.grantHash...)
	expect := append([]byte(nil), marker...)
	expect[0] = 2
	if server {
		marker, expect = expect, marker
	}
	deadline, _ := ctx.Deadline()
	_ = p.stream.SetDeadline(deadline)
	stopMarker := context.AfterFunc(ctx, func() { _ = p.stream.SetDeadline(time.Now()) })
	defer stopMarker()
	var got [49]byte
	if !server {
		_, err = p.stream.Write(marker)
	}
	if err == nil {
		_, err = io.ReadFull(p.stream, got[:])
	}
	if err != nil || !bytes.Equal(got[:], expect) {
		return nil, nil
	}
	if server {
		if _, err := p.stream.Write(marker); err != nil {
			return nil, nil
		}
	}
	if !stopMarker() || ctx.Err() != nil {
		return nil, nil
	}
	_ = p.stream.SetDeadline(time.Time{})
	state := p.connection.ConnectionState().TLS
	binding, err := state.ExportKeyingMaterial("EXPORTER-Wendy-Tunnel-Direct-v1",
		canonical([]byte(a.claims.Aud), []byte(a.claims.Session), a.start.AttemptId, a.grantHash), 32)
	if err != nil {
		return nil, nil
	}
	ready = true
	return p, binding
}

func (a *directAttempt) directTLS(server bool) (*tls.Config, error) {
	ownUsage, peerUsage, peerPin := x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth, a.claims.Agent
	if server {
		ownUsage, peerUsage, peerPin = peerUsage, ownUsage, a.claims.Caller
	}
	leaf := &x509.Certificate{
		NotBefore: time.Now().Add(-time.Minute), NotAfter: usableUntil(a.claims.RelayExp),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{ownUsage},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &a.signing.PublicKey, a.signing)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{"wendy-tunnel-direct/1"}, SessionTicketsDisabled: true,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: a.signing}},
		// The verified Cloud grant pins the key for this exact peer role.
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 {
				return fmt.Errorf("expected one direct tunnel peer certificate")
			}
			peer := state.PeerCertificates[0]
			pub, ok := peer.PublicKey.(*ecdsa.PublicKey)
			if !ok || pub.Curve != elliptic.P256() {
				return fmt.Errorf("invalid direct tunnel peer key")
			}
			spki, err := x509.MarshalPKIXPublicKey(pub)
			if err != nil || !bytes.Equal(spki, peer.RawSubjectPublicKeyInfo) || binding(spki) != peerPin ||
				peer.KeyUsage != x509.KeyUsageDigitalSignature || len(peer.ExtKeyUsage) != 1 || peer.ExtKeyUsage[0] != peerUsage {
				return fmt.Errorf("invalid direct tunnel peer binding")
			}
			return peer.CheckSignature(peer.SignatureAlgorithm, peer.RawTBSCertificate, peer.Signature)
		},
	}
	if server {
		cfg.ClientAuth = tls.RequireAnyClientCert
	} else {
		cfg.InsecureSkipVerify = true // VerifyConnection checks the Cloud grant's key pin.
	}
	return cfg, nil
}

// Filter the socket before QUIC sees packets so it cannot change the peer tuple.
type directPeerSocket struct {
	net.PacketConn
	socket *net.UDPConn
	peer   netip.AddrPort
}

func (s *directPeerSocket) SetReadBuffer(n int) error  { return s.socket.SetReadBuffer(n) }
func (s *directPeerSocket) SetWriteBuffer(n int) error { return s.socket.SetWriteBuffer(n) }
func (s *directPeerSocket) SyscallConn() (syscall.RawConn, error) {
	return s.socket.SyscallConn()
}

func (s *directPeerSocket) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := s.PacketConn.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		udp := addr.(*net.UDPAddr).AddrPort()
		if netip.AddrPortFrom(udp.Addr().Unmap(), udp.Port()) != s.peer {
			continue
		}
		if n == 20 && binary.BigEndian.Uint16(p[:2]) == 0x0011 && binary.BigEndian.Uint32(p[4:8]) == stunCookie {
			continue
		}
		return n, addr, nil
	}
}
