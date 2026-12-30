package cloudtransport

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func TestCloudLANBrowseRetainsResultsUntilRosterIsReady(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	asset := Asset{Legacy: &cloudpb.Asset{Id: 42, Name: "camera"}}
	var c Client
	calls := 0
	c.LANStream = func(ctx context.Context, opts discovery.StreamOptions) <-chan discovery.LANEvent {
		calls++
		if !opts.UseCache || opts.Prober != nil {
			t.Error("browse should collect routing hints without authenticating devices")
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > cloudLANBrowseTimeout {
			t.Error("browse has no bounded deadline")
		}
		out := make(chan discovery.LANEvent, 3)
		for _, d := range []models.LANDevice{
			{ID: "other-device", IsMTLS: true, IPAddress: "192.168.100.51", Port: 50052},
			{ID: "42", IsMTLS: false, IPAddress: "192.168.100.52", Port: 50052},
			{ID: "42", IsMTLS: true, IPAddress: "192.168.100.50", Port: 50052},
		} {
			out <- discovery.LANEvent{Kind: discovery.LANFound, Device: d}
		}
		close(out)
		return out
	}
	ctx, cancel := c.StartLANBrowse(context.Background())
	defer cancel()
	// Model a roster response arriving after the browse has already finished.
	<-ctx.Value(cloudLANBrowseKey{}).(*cloudLANBrowse).done
	if ctx.Err() != nil {
		t.Fatal("browse completion canceled the connection context")
	}
	got := (Client{}).LocalCandidates(ctx, asset, asset.identity(auth))
	if !reflect.DeepEqual(got, []string{"192.168.100.50:50052", "192.168.100.50:50053"}) || calls != 1 {
		t.Fatalf("candidates = %v, browses = %d; want selected device and no second browse", got, calls)
	}
}

func TestCloudLANBrowseUsesMatchBeforeScanFinishes(t *testing.T) {
	browse := &cloudLANBrowse{
		done: make(chan struct{}), updated: make(chan struct{}, 1),
		devices: []models.LANDevice{{ID: "selected"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	found := false
	browse.visit(ctx, func(d models.LANDevice) bool { found = d.ID == "selected"; return found })
	if !found || ctx.Err() != nil {
		t.Fatal("matching sighting waited for the entire browse")
	}
}

func TestCloudLANBrowseSkippedForTunnelOnlyConnections(t *testing.T) {
	var c Client
	c.LANStream = func(context.Context, discovery.StreamOptions) <-chan discovery.LANEvent {
		t.Error("tunnel-only connection browsed the LAN")
		out := make(chan discovery.LANEvent)
		close(out)
		return out
	}
	ctx, cancel := c.StartLANBrowse(tunnelsession.RequireTunnel(context.Background()))
	defer cancel()
	if ctx.Value(cloudLANBrowseKey{}) != nil {
		t.Fatal("tunnel-only connection carries LAN browse results")
	}
}

func TestCloudLANBrowseCancellation(t *testing.T) {
	var c Client
	c.LANStream = func(ctx context.Context, _ discovery.StreamOptions) <-chan discovery.LANEvent {
		out := make(chan discovery.LANEvent)
		go func() { <-ctx.Done(); close(out) }()
		return out
	}
	ctx, cancel := c.StartLANBrowse(context.Background())
	cancel() // Includes a failed Cloud roster lookup or identity mismatch.
	select {
	case <-ctx.Value(cloudLANBrowseKey{}).(*cloudLANBrowse).done:
	case <-time.After(time.Second):
		t.Fatal("canceled browse did not stop")
	}
	if ctx.Err() != nil {
		t.Fatal("canceling the browse canceled the parent connection")
	}
}

func TestCloudLANCandidatesAddBrowseSightingsToCloudHint(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	hint := "10.1.2.3"
	a := &cloudpb.Asset{Id: 42, Name: "camera", IpAddress: &hint}
	asset := Asset{Legacy: a}
	// The browse is still running. Its DHCP-renewed sighting is used without
	// waiting for the browse to finish.
	browse := &cloudLANBrowse{done: make(chan struct{}), updated: make(chan struct{}, 1), devices: []models.LANDevice{
		{ID: "other-device", IsMTLS: true, IPAddress: "192.168.100.51", Port: 50052},
		{ID: "42", IsMTLS: true, IPAddress: "192.168.100.60", Port: 50052},
	}}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), cloudLANBrowseKey{}, browse), time.Second)
	defer cancel()
	got := (Client{}).LocalCandidates(ctx, asset, asset.identity(auth))
	want := []string{"10.1.2.3:50052", "192.168.100.60:50052", "192.168.100.60:50053"}
	if !reflect.DeepEqual(got, want) || ctx.Err() != nil {
		t.Fatalf("candidates = %v (ctx err %v), want %v without waiting", got, ctx.Err(), want)
	}
}
