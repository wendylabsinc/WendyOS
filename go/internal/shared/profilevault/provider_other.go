//go:build !android && (!ios || !cgo)

package profilevault

// Never provide a software fallback for a mobile build without Keychain.
func platformSeal(string, []byte) ([]byte, error) { return nil, ErrUnavailable }
func platformOpen(string, []byte) ([]byte, error) { return nil, ErrUnavailable }
