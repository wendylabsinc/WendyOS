package tunnelsession_test

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

func TestCarriedGenerationCannotAcquireAfterResume(t *testing.T) {
	var session tunnelsession.Session
	session.SetActive(true)
	defer session.SetActive(false)
	ctx := tunnelsession.Carry(t.Context(), session.Context(t.Context()))
	generation, ok := tunnelsession.FromContext(ctx)
	if !ok || generation.Closed() {
		t.Fatal("active scope was not carried")
	}
	auth := &config.AuthConfig{Name: "test"}
	features := generation.Features(auth, "asset", "identity")
	if generation.Features(auth, "asset", "identity") != features {
		t.Fatal("probe observation was not shared")
	}
	session.SetActive(false)
	session.SetActive(true)
	if !generation.Closed() {
		t.Fatal("paused scope reopened")
	}
	current, ok := tunnelsession.FromContext(session.Context(t.Context()))
	if !ok || current.Features(auth, "asset", "identity") == features {
		t.Fatal("probe observation crossed account boundary")
	}
	_, _, err := tunnelsession.Acquire(ctx, auth, "issuer", true, func(*config.AuthConfig, string) (*tunnelsession.Authorization, error) {
		t.Fatal("stale caller reached credential owner")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("old generation: %v", err)
	}
}
