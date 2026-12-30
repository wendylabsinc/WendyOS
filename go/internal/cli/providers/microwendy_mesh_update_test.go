package providers

import (
	"context"
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/mesh"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

func TestLiteNetProviderAppliesPartialSettingsOnSelectedConnection(t *testing.T) {
	prior := connectLiteNetClient
	t.Cleanup(func() { connectLiteNetClient = prior })
	client := &netSettingsFixture{config: &pb.WendyComNetConfig{Enabled: true, Ble: true, WifiLinks: 2}}
	device := models.ExternalDevice{ID: "selected"}
	calls := 0
	connectLiteNetClient = func(_ context.Context, _ *MicroWendyProvider, got models.ExternalDevice) (liteNetClient, error) {
		calls++
		if got.ID != device.ID {
			t.Fatal("changed the selected device")
		}
		return client, nil
	}
	status, err := (&MicroWendyProvider{}).ApplyNet(t.Context(), device, mesh.Update{Participate: proto.Bool(false)})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || client.closed != 1 || !slices.Equal(client.calls, []string{"get", "set"}) {
		t.Fatalf("connections=%d closes=%d requests=%v", calls, client.closed, client.calls)
	}
	if status.GetDesired().GetEnabled() || !status.GetDesired().GetBle() || status.GetDesired().GetWifiLinks() != 2 {
		t.Fatal("partial update lost saved carrier settings")
	}
}
