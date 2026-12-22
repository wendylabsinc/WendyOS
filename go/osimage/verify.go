package osimage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
)

// SHA256File streams a file and returns its hexadecimal digest.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ChecksumError reports a finished download that is not the image the
// manifest describes.
type ChecksumError struct{ Got, Want string }

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("the downloaded image does not match the checksum in the manifest (got %s, manifest says %s)", e.Got, e.Want)
}

// Verify checks a supplied image without changing it. A caller supporting
// historical unsigned manifests must explicitly decide whether to skip it.
func Verify(path, checksum string) error {
	checksum = strings.TrimSpace(checksum)
	if checksum == "" {
		return fmt.Errorf("no checksum supplied")
	}
	got, err := SHA256File(path)
	if err != nil {
		return fmt.Errorf("verifying the download: %w", err)
	}
	if !strings.EqualFold(got, checksum) {
		return &ChecksumError{Got: got, Want: checksum}
	}
	return nil
}
