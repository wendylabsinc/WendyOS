package liteconnect

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

func TestSensorLinkPreflight(t *testing.T) {
	device := models.ExternalDevice{ID: "board", ConnectionInfo: map[string]string{"needsInstall": "true"}}
	var unsupported *AppRequirementsUnsupportedError
	if client, err := ConnectSensorLinkContext(t.Context(), device); client != nil || !errors.As(err, &unsupported) || unsupported.Device.ID != device.ID {
		t.Fatalf("missing firmware: got client %v, error %v", client, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	delete(device.ConnectionInfo, "needsInstall")
	if client, err := ConnectSensorLinkContext(ctx, device); client != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled setup: got client %v, error %v", client, err)
	}
}

func TestResolveBoardPreservesAccountErrors(t *testing.T) {
	unavailable := errors.New("credentials are unavailable")
	_, _, err := ResolveBoard(t.Context(), "board", func() (*config.AuthConfig, error) { return nil, unavailable })
	if !errors.Is(err, unavailable) {
		t.Fatalf("lost account error: %v", err)
	}
}
