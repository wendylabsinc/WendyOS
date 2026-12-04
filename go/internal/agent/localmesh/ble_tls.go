package localmesh

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// BLEKeyExchangeGroups supplies the groups admitted on Wendy Net BLE.
func BLEKeyExchangeGroups() []tls.CurveID {
	return []tls.CurveID{tls.X25519MLKEM768, tls.X25519}
}

// CheckBLEKeyExchange applies after peer authentication, including on resumed
// sessions. WendyOS and the operator are full peers, so only a classical Lite
// certificate at the remote end can authorize X25519.
func (c *Credentials) CheckBLEKeyExchange(state tls.ConnectionState, peer meshid.Device, now time.Time, usage x509.ExtKeyUsage) error {
	switch state.CurveID {
	case tls.X25519MLKEM768:
		return nil
	case tls.X25519:
		if c.hasClassicalLiteIssuer(state.PeerCertificates, peer, now, usage) {
			return nil
		}
		return fmt.Errorf("BLE key exchange %v requires an authenticated classical Lite peer for X25519 fallback", state.CurveID)
	default:
		return fmt.Errorf("unsupported BLE key exchange %v", state.CurveID)
	}
}

func (c *Credentials) hasClassicalLiteIssuer(chain []*x509.Certificate, peer meshid.Device, now time.Time, usage x509.ExtKeyUsage) bool {
	if !peer.IsValid() || peer.IsOperator() || len(chain) == 0 {
		return false
	}
	leaf := chain[0]
	key, isEC := leaf.PublicKey.(*ecdsa.PublicKey)
	tenant := peer.Tenant().String()
	if leaf.IsCA || !isEC || key.Curve != elliptic.P256() || leaf.SignatureAlgorithm != x509.ECDSAWithSHA256 ||
		leaf.Issuer.CommonName != tenant+" Lite Device CA" {
		return false
	}
	wire := make([][]byte, len(chain))
	for i, certificate := range chain {
		wire[i] = certificate.Raw
	}
	now = certificateWallTime(c.timePolicy, now)
	base, leafTime := now, now
	if c.timePolicy != nil {
		base = c.timePolicy.BaseTime(now)
		leafTime = c.timePolicy.LeafTimeAtBase(base, leaf.NotBefore)
	}
	peers := append([]*x509.Certificate(nil), chain[1:]...)
	for _, der := range c.knownIssuerCandidates(wire, now)[len(wire):] {
		issuer, err := x509.ParseCertificate(der)
		if err != nil {
			return false
		}
		peers = append(peers, issuer)
	}
	return certs.VerifyPeerCertificateIssuer(leaf, peers, c.primaryRoots, usage, base, leafTime, func(issuer *x509.Certificate) bool {
		return estcacerts.IsLiteDeviceCA(issuer, tenant)
	}) == nil
}
