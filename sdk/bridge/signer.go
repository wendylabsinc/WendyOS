package bridge

/*
#include <stdlib.h>
#include "WendyNative.h"

static inline int signer_create(WendySignerProvider s, void **ref, size_t *n, void *pub, size_t len) {
	return s.create(ref, n, pub, len);
}
static inline int signer_restore(WendySignerProvider s, const void *ref, size_t n, void *pub, size_t len) {
	return s.restore(ref, n, pub, len);
}
static inline int signer_sign(WendySignerProvider s, const void *ref, size_t n, const void *msg, size_t len, void *sig, size_t size) {
	return s.sign(ref, n, msg, len, sig, size);
}
*/
import "C"

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"errors"
	"io"
	"unsafe"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/viewer"
)

// Keep the status through wrapping by the account, request and TLS layers.
// Unrecognized platform errors stay storage errors and never request sign-in.
type signerFailure int

func (s signerFailure) Error() string { return "platform signing failed" }
func (s signerFailure) Unwrap() error { return deviceclient.ErrStorage }

func bridgeFailure(err error) string {
	if err == nil {
		return ""
	}
	var status signerFailure
	if errors.As(err, &status) {
		switch status {
		case C.WENDY_SIGNER_UNSUPPORTED:
			return "hardwareUnavailable"
		case C.WENDY_SIGNER_LOCKED:
			return "locked"
		case C.WENDY_SIGNER_CANCELLED:
			return "closed"
		case C.WENDY_SIGNER_INVALIDATED:
			return "invalidated"
		default:
			return "storage"
		}
	}
	return viewer.Failure(err)
}

// A connected device can keep signing after its account and store are closed.
// Only process-lifetime functions and a private copy of the opaque reference
// travel with that snapshot.
type nativeProvider struct{ callbacks C.WendySignerProvider }

// Matches the maximum opaque key reference accepted by the session store.
const maxReference = 128 << 10

func (p nativeProvider) valid() bool {
	return p.callbacks.create != nil && p.callbacks.restore != nil && p.callbacks.sign != nil
}

func (p nativeProvider) CreateSigner() (crypto.Signer, []byte, error) {
	var ref unsafe.Pointer
	var n C.size_t
	pub := make([]byte, mldsa.MLDSA65().PublicKeySize())
	status := C.signer_create(p.callbacks, &ref, &n, unsafe.Pointer(&pub[0]), C.size_t(len(pub)))
	defer C.free(ref)
	if status != C.WENDY_SIGNER_SUCCESS {
		return nil, nil, signerFailure(status)
	}
	if ref == nil || n == 0 || n > maxReference {
		return nil, nil, deviceclient.ErrStorage
	}
	data := unsafe.Slice((*byte)(ref), int(n))
	defer clear(data)
	key, err := newNativeSigner(pub, data, p.sign)
	if err != nil {
		return nil, nil, err
	}
	return key, bytes.Clone(data), nil
}

func (p nativeProvider) RestoreSigner(reference []byte) (crypto.Signer, error) {
	if len(reference) == 0 || len(reference) > maxReference {
		return nil, deviceclient.ErrStorage
	}
	pub := make([]byte, mldsa.MLDSA65().PublicKeySize())
	status := C.signer_restore(p.callbacks, unsafe.Pointer(&reference[0]), C.size_t(len(reference)), unsafe.Pointer(&pub[0]), C.size_t(len(pub)))
	if status != C.WENDY_SIGNER_SUCCESS {
		return nil, signerFailure(status)
	}
	return newNativeSigner(pub, reference, p.sign)
}

func (p nativeProvider) sign(ref, msg, sig []byte) error {
	status := C.signer_sign(p.callbacks, unsafe.Pointer(&ref[0]), C.size_t(len(ref)),
		unsafe.Pointer(unsafe.SliceData(msg)), C.size_t(len(msg)), unsafe.Pointer(&sig[0]), C.size_t(len(sig)))
	if status != C.WENDY_SIGNER_SUCCESS {
		return signerFailure(status)
	}
	return nil
}

type nativeSigner struct {
	public    *mldsa.PublicKey
	reference []byte
	sign      func(ref, msg, sig []byte) error
}

func newNativeSigner(pub, ref []byte, sign func([]byte, []byte, []byte) error) (*nativeSigner, error) {
	key, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pub)
	if err != nil {
		return nil, deviceclient.ErrStorage
	}
	return &nativeSigner{key, bytes.Clone(ref), sign}, nil
}

func (s *nativeSigner) Public() crypto.PublicKey { return s.public }

func (s *nativeSigner) Sign(_ io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts != nil && opts.HashFunc() != 0 {
		return nil, errors.New("platform signer requires an unhashed message")
	}
	if options, ok := opts.(*mldsa.Options); ok && options != nil && options.Context != "" {
		return nil, errors.New("platform signer requires an empty signature context")
	}
	signature := make([]byte, mldsa.MLDSA65().SignatureSize())
	if err := s.sign(s.reference, message, signature); err != nil {
		return nil, err
	}
	// Catch an invalidated reference or mismatched key before sending a request.
	if err := mldsa.Verify(s.public, message, signature, nil); err != nil {
		return nil, deviceclient.ErrStorage
	}
	return signature, nil
}
