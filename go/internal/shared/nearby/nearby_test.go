package nearby

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

func TestNearbyLANProbeKeepsStableIdentityAndErrors(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	for _, wantErr := range []error{nil, context.Canceled} {
		probes := Probes{Agent: func(ctx context.Context, d models.LANDevice) (models.LANDevice, error) {
			d.PrincipalURI, d.TenantUUID = "observed", "tenant"
			d.AgentVersion = "1.0"
			return d, wantErr
		}}
		opts := probes.Options(t.Context())
		if !opts.UseCache || opts.Exclude == nil || opts.Supplemental == nil {
			t.Fatal("missing cache, simulator filter or mesh stream")
		}
		got, err := opts.Prober(t.Context(), models.LANDevice{Hostname: "board.local"})
		if !errors.Is(err, wantErr) || got.PrincipalURI != "" || got.TenantUUID != "" || got.AgentVersion != "1.0" || got.Hostname != "board.local" {
			t.Fatalf("unexpected row %+v, err %v", got, err)
		}
	}
}

func TestNearbyWithoutAgentProbe(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	opts := (Probes{}).Options(t.Context())
	if opts.Prober != nil {
		t.Fatal("nil transport should leave mDNS-only discovery")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range opts.Supplemental(ctx) {
		t.Fatal("unexpected event on canceled scan")
	}
}
