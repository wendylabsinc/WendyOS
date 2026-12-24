//go:build !windows

package swifttoolchain

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	shared "github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
)

func TestNonInteractiveProductGuidance(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo '{"targets":[{"type":"executable","name":"A"},{"type":"executable","name":"B"}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "swift"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	_, err := FindSwiftProductWithActiveSwiftOptions(dir, "", false)
	var ambiguous *shared.AmbiguousProductError
	if !errors.As(err, &ambiguous) || !strings.Contains(err.Error(), "(A, B); use --product to select one") {
		t.Fatalf("missing CLI guidance: %v", err)
	}
}
