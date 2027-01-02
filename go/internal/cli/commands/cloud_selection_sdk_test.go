package commands

import (
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestCloudDiscoveryMatchesDeviceSDK(t *testing.T) {
	rows := []*cloudpbv2.Asset{{Id: "one", Name: "two"}, {Id: "two", Name: "Front"}, {Id: "three", Name: "front"}}
	malformed := []*cloudpbv2.Asset{{Name: "missing-id"}}
	for _, tc := range []struct {
		name                string
		rows                []*cloudpbv2.Asset
		selector, id, class string
	}{
		{"no devices", nil, "", "", "no_device"},
		{"unknown", rows, "unknown", "", "no_device"},
		{"sole device", rows[:1], "", "one", ""},
		{"explicit ID wins", rows, " TWO ", "two", ""},
		{"unique name", rows[:2], "FRONT", "two", ""},
		{"ambiguous name", rows, "front", "", "device_ambiguous"},
		{"implicit ambiguous", rows, "", "", "device_ambiguous"},
		{"sole without ID", malformed, "", "", "no_device"},
		{"named without ID", malformed, "missing-id", "", "no_device"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var devices []cloudDiscoveryDevice
			for _, row := range tc.rows {
				devices = append(devices, cloudDiscoveryDevice{cloudAssetMetadata: row, v2: row, key: row.GetId()})
			}
			cli, cliErr := resolveCloudDiscoveryDevice(devices, tc.selector)
			sdk, sdkErr := deviceclient.SelectAsset(tc.rows, tc.selector)
			wantErr := map[string]error{"no_device": deviceclient.ErrDeviceMissing, "device_ambiguous": deviceclient.ErrDeviceAmbiguous}[tc.class]
			if !errors.Is(sdkErr, wantErr) || sdk.GetId() != tc.id || cli.key != tc.id || ExecutionErrorClass(cliErr) != tc.class {
				t.Fatalf("CLI = (%q, %v), SDK = (%q, %v), want (%q, %q)", cli.key, cliErr, sdk.GetId(), sdkErr, tc.id, tc.class)
			}
		})
	}
}
