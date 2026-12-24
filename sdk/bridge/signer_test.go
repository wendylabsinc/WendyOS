package bridge

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
)

func TestNativeSigner(t *testing.T) {
	// The synthetic provider keeps the key private and accepts raw messages.
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	ref := []byte{1, 0, 2}
	sign := func(reference, message, signature []byte) error {
		if !bytes.Equal(reference, []byte{1, 0, 2}) {
			return signerFailure(5)
		}
		signed, err := key.Sign(nil, message, nil)
		if err != nil {
			return err
		}
		copy(signature, signed)
		return nil
	}
	signer, err := newNativeSigner(key.PublicKey().Bytes(), ref, sign)
	if err != nil {
		t.Fatal(err)
	}
	clear(ref) // A connection can outlive the account's copy of the record.
	if !key.PublicKey().Equal(signer.Public()) {
		t.Fatal("lost signer identity")
	}
	for _, msg := range [][]byte{nil, {1, 0, 2}} {
		signature, err := signer.Sign(nil, msg, &mldsa.Options{})
		if err != nil || mldsa.Verify(key.PublicKey(), msg, signature, nil) != nil {
			t.Fatalf("message was not signed intact: %v", err)
		}
	}
	csr, err := x509.CreateCertificateRequest(nil, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "test operator"},
	}, signer)
	if err != nil {
		t.Fatal(err)
	}
	req, err := x509.ParseCertificateRequest(csr)
	if err != nil || req.CheckSignature() != nil || !key.PublicKey().Equal(req.PublicKey) {
		t.Fatal("invalid certificate request")
	}
}

func TestNativeSignerRejectsUnsupportedInputsAndBadOutput(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	sign := func(_, _, _ []byte) error { calls++; return nil }
	if _, err := newNativeSigner([]byte{1}, []byte{2}, sign); !errors.Is(err, deviceclient.ErrStorage) {
		t.Fatal("accepted invalid public key")
	}
	signer, err := newNativeSigner(key.PublicKey().Bytes(), []byte{2}, sign)
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []crypto.SignerOpts{crypto.SHA256, crypto.MLDSAMu, &mldsa.Options{Context: "test"}} {
		if _, err := signer.Sign(nil, []byte("test"), opts); err == nil || calls != 0 {
			t.Fatal("unsupported signing mode reached provider")
		}
	}
	if sig, err := signer.Sign(nil, nil, nil); sig != nil || !errors.Is(err, deviceclient.ErrStorage) {
		t.Fatal("invalid signature returned to caller")
	}
}

func TestNativeSignerFailure(t *testing.T) {
	for status, want := range map[signerFailure]string{
		1: "storage", 2: "hardwareUnavailable", 3: "locked", 4: "closed", 5: "invalidated", 99: "storage",
	} {
		err := fmt.Errorf("operator: %w", status)
		if !errors.Is(err, deviceclient.ErrStorage) || bridgeFailure(err) != want {
			t.Fatalf("callback status %d mapped to %q, want %q", status, bridgeFailure(err), want)
		}
	}
	if bridgeFailure(nil) != "" || bridgeFailure(deviceclient.ErrSignIn) != "signIn" {
		t.Fatal("ordinary accounts changed error mapping")
	}
}

// Only key creation is reached by a login with a browser redirect and no
// supplied email. This fixture must never contact an external service.
type lockedProvider struct{ deviceclient.SignerProvider }

func (lockedProvider) CreateSigner() (crypto.Signer, []byte, error) {
	return nil, nil, signerFailure(3)
}

func TestOpaqueBeginCannotFallBackToSoftware(t *testing.T) {
	account, err := deviceclient.NewOpaqueAccount(deployment, nil, lockedProvider{})
	if err != nil {
		t.Fatal(err)
	}
	h := registerAccount(account, nil, func() {}).Handle
	defer closeHandle(h)
	for range 2 {
		r := call(t.Context(), request{Op: "begin", Handle: h, Redirect: "https://app.example/auth/callback"})
		if r.URL != "" || r.Error != "locked" {
			t.Fatalf("locked provider returned URL=%t error=%q", r.URL != "", r.Error)
		}
	}
}

func TestNativeProviderValidatesReferenceBeforeCallback(t *testing.T) {
	var provider nativeProvider
	if provider.valid() {
		t.Fatal("missing callbacks accepted")
	}
	for _, ref := range [][]byte{nil, make([]byte, maxReference+1)} {
		if _, err := provider.RestoreSigner(ref); !errors.Is(err, deviceclient.ErrStorage) {
			t.Fatal("invalid reference reached provider")
		}
	}
}
