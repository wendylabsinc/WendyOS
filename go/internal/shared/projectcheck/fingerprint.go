package projectcheck

import (
	"os"
	"path/filepath"
	"strings"
)

// ServiceFingerprintKey scopes a local deployment record to one service.
func ServiceFingerprintKey(appID, service string) string {
	return appID + "/svc/" + service
}

// InvalidateServiceFingerprint forgets the local image identity even if the
// remote build failed. The tag may have changed before the response was lost.
func InvalidateServiceFingerprint(appID, service, deviceKey string) {
	if path, err := DeployFingerprintPath(ServiceFingerprintKey(appID, service), deviceKey); err == nil {
		_ = os.Remove(path)
	}
}

// DeployFingerprintPath returns the on-disk location for an app+device
// fingerprint. deviceKey identifies the target device (see DeviceFingerprintKey).
func DeployFingerprintPath(appID, deviceKey string) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cacheDir, "wendy", "deploy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := SanitizeCacheKey(appID) + "_" + SanitizeCacheKey(deviceKey) + ".json"
	return filepath.Join(dir, name), nil
}

// SanitizeCacheKey makes a string safe to use as a filename component.
func SanitizeCacheKey(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}
