package profilevault

import (
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/androidhost"
)

// Android Keystore returns the IV followed by the ciphertext and tag. The
// existing platform channel encodes byte slices as base64 on both sides.
const androidOverhead = 12 + 16

func platformSeal(purpose string, data []byte) ([]byte, error) {
	return androidProfile("profile.seal", purpose, data, len(data)+androidOverhead)
}

func platformOpen(purpose string, data []byte) ([]byte, error) {
	return androidProfile("profile.open", purpose, data, len(data)-androidOverhead)
}

func androidProfile(method, purpose string, data []byte, expected int) ([]byte, error) {
	if purpose == "" || expected < 0 {
		return nil, errors.New("invalid protected Android profile")
	}
	if data == nil {
		data = []byte{}
	}
	args := map[string][]byte{"purpose": []byte(purpose), "data": data}
	var result []byte
	if err := androidhost.Call(method, args, &result); err != nil || result == nil || len(result) != expected {
		// Never propagate a provider's diagnostic or a JSON fragment containing credentials.
		return nil, errors.New("Android Keystore could not access the protected profile")
	}
	return result, nil
}
