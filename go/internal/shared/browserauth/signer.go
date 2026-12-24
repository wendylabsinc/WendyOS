package browserauth

import (
	"crypto"
	"crypto/mldsa"
	"errors"
	"io"
)

// SignerProvider manages opaque operator keys. The returned reference must be
// device-bound and safe to persist with the tokens in protected storage.
type SignerProvider interface {
	CreateSigner() (crypto.Signer, []byte, error)
	RestoreSigner(reference []byte) (crypto.Signer, error)
}

type opaqueSigner struct{ crypto.Signer }

func checkedSigner(key crypto.Signer, reference []byte, err error) (crypto.Signer, error) {
	if err != nil {
		return nil, storageError(err)
	}
	if key != nil && len(reference) > 0 && len(reference) <= 128<<10 {
		if pub, ok := key.Public().(*mldsa.PublicKey); ok && pub != nil && pub.Parameters() == mldsa.MLDSA65() {
			return &opaqueSigner{key}, nil
		}
	}
	return nil, storageError(errors.New("expected an opaque ML-DSA-65 operator key and reference"))
}

func (k *opaqueSigner) Sign(r io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	signature, err := k.Signer.Sign(r, message, opts)
	return signature, storageError(err)
}
