//go:build !ios && !android

package meshhost_test

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/meshhost"
)

func TestExplicitHelperOrEmbedded(t *testing.T) {
	if err := meshhost.Configure(t.TempDir()); err == nil {
		t.Fatal("accepted a directory as explicit helper")
	}
	if err := meshhost.Configure(""); err != nil {
		t.Fatal(err)
	}
	if err := meshhost.SetActive(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if active, _ := sessionbroker.EmbeddedStatus(); active {
		t.Fatal("embedded broker still active")
	}
	if err := meshhost.SetActive(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if active, err := sessionbroker.EmbeddedStatus(); !active || err != nil {
		t.Fatalf("resume: %v %v", active, err)
	}
}
