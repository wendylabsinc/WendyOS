package commands

import (
	"context"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestCloudLANBrowseOverlapsRosterLookup(t *testing.T) {
	const tenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	const assetID = "7791d76e-a942-4a8e-b582-063d063b5623"
	auth := config.AuthConfig{CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{
		PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/test",
	}}}
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{auth}})
	oldStream, oldFetch, oldConnect := cloudLANStream, fetchDefaultCloudAssetsV2Fn, connectDefaultCloudAssetV2Fn
	t.Cleanup(func() {
		cloudLANStream, fetchDefaultCloudAssetsV2Fn, connectDefaultCloudAssetV2Fn = oldStream, oldFetch, oldConnect
	})
	rosterStarted := make(chan struct{})
	cloudLANStream = func(ctx context.Context, _ discovery.StreamOptions) <-chan discovery.LANEvent {
		out := make(chan discovery.LANEvent)
		go func() {
			defer close(out)
			select {
			case <-rosterStarted:
			case <-ctx.Done():
			}
		}()
		return out
	}
	fetchDefaultCloudAssetsV2Fn = func(ctx context.Context, _ *config.AuthConfig, _ bool) ([]*cloudpbv2.Asset, error) {
		close(rosterStarted)
		done := cloudtransport.BrowseDone(ctx)
		if done == nil {
			t.Fatal("roster lookup started without a parallel LAN browse")
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("LAN browse could not finish while roster lookup was running")
		}
		return []*cloudpbv2.Asset{{Id: assetID}}, nil
	}
	connectDefaultCloudAssetV2Fn = func(ctx context.Context, _ *config.AuthConfig, _ *cloudpbv2.Asset, _ string) (*grpcclient.AgentConnection, error) {
		if ctx.Err() != nil || cloudtransport.BrowseDone(ctx) == nil {
			t.Error("connection lost the browse results or inherited its cancellation")
		}
		return &grpcclient.AgentConnection{}, nil
	}
	selected, err := connectCloudDeviceSelector(context.Background(), cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: tenant, AssetUUID: assetID})
	if err != nil {
		t.Fatal(err)
	}
	selected.Close()
}
