// Package profilevault protects files owned by the mobile app and its VPN
// extension. Only initial migration accepts legacy plaintext. Ordinary reads
// never treat a locked store, an unknown format or a failed open as a login.
package profilevault

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
)

const header = "WENDY-VAULT:1\n"

// Enabled reports whether the platform requires protected mobile storage.
func Enabled() bool { return runtime.GOOS == "ios" || runtime.GOOS == "android" }

// ErrUnavailable means a profile could not be accessed safely. The caller
// should preserve it and retry when the device credential store is available.
var ErrUnavailable = errors.New("protected Wendy profile unavailable; unlock the device and retry")

type operation func(string, []byte) ([]byte, error)
type protector struct{ seal, open operation }

var platform = protector{platformSeal, platformOpen}

// Seal binds the ciphertext to the record type and version. The same suite
// of files must survive an iOS container change, so purposes are relative.
func Seal(purpose string, data []byte) ([]byte, error) {
	if !Enabled() {
		return data, nil
	}
	return platform.protect(purpose, data)
}

// Open reads a protected mobile record, or an ordinary CLI file elsewhere.
func Open(purpose string, data []byte) ([]byte, error) {
	if !Enabled() {
		if bytes.HasPrefix(data, []byte("WENDY-VAULT:")) {
			return nil, ErrUnavailable
		}
		return data, nil
	}
	return platform.reveal(purpose, data)
}

func (p protector) protect(purpose string, data []byte) ([]byte, error) {
	if purpose == "" {
		return nil, ErrUnavailable
	}
	blob, err := p.seal(header+purpose, data)
	if err != nil || len(blob) == 0 {
		return nil, fmt.Errorf("%w (write)", ErrUnavailable)
	}
	return append([]byte(header), blob...), nil
}

func (p protector) reveal(purpose string, data []byte) ([]byte, error) {
	blob, ok := bytes.CutPrefix(data, []byte(header))
	if !ok || len(blob) == 0 || purpose == "" {
		return nil, fmt.Errorf("%w (unexpected file format)", ErrUnavailable)
	}
	cleartext, err := p.open(header+purpose, blob)
	if err != nil {
		return nil, fmt.Errorf("%w (read)", ErrUnavailable)
	}
	return cleartext, nil
}
