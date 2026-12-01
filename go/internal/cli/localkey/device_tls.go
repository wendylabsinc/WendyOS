package localkey

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// ErrEnrolledDevice identifies a certificate that cannot represent a Closed device.
var ErrEnrolledDevice = errors.New("device is cloud-enrolled; local operator keys are not used")

// DeviceTLSConfig authenticates a Closed device serving gRPC or the registry.
// During first contact, the gRPC caller passes nil and checks or records the
// public key after the handshake proves possession. Registry callers must
// supply the key from that authenticated connection.
func DeviceTLSConfig(key crypto.Signer, deviceSPKI []byte) (*tls.Config, error) {
	cert, err := Certificate(key, time.Now())
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		// Closed devices have no CA or DNS identity. VerifyConnection checks
		// the self-signed device credential and the expected public key.
		InsecureSkipVerify: true, //nolint:gosec
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("device presented no certificate")
			}
			leaf := cs.PeerCertificates[0]
			if _, found, err := certs.IdentityFromCert(leaf); found || err != nil {
				return ErrEnrolledDevice
			}
			pub, ok := leaf.PublicKey.(*mldsa.PublicKey)
			if !ok || pub.Parameters() != mldsa.MLDSA65() || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
				return errors.New("device must present an ML-DSA-65 server certificate")
			}
			if deviceSPKI != nil && !bytes.Equal(leaf.RawSubjectPublicKeyInfo, deviceSPKI) {
				return errors.New("device presented a different key than the authenticated connection")
			}
			return leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature)
		},
	}, nil
}
