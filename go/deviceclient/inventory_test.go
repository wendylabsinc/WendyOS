package deviceclient_test

import (
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	cloud "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestSelectAsset(t *testing.T) {
	rows := []*cloud.Asset{{Id: "a", Name: "camera"}, {Id: "b", Name: "Camera"}, {Id: "c", Name: "a"}}
	for _, tc := range []struct {
		selector string
		want     string
		problem  error
	}{
		{" A ", "a", nil}, {"C", "c", nil}, {"camera", "", deviceclient.ErrDeviceAmbiguous}, {"", "", deviceclient.ErrDeviceAmbiguous}, {"unknown", "", deviceclient.ErrDeviceMissing},
	} {
		a, err := deviceclient.SelectAsset(rows, tc.selector)
		if !errors.Is(err, tc.problem) || a.GetId() != tc.want {
			t.Errorf("%q: got %q, %v", tc.selector, a.GetId(), err)
		}
	}
	if a, err := deviceclient.SelectAsset(rows[:1], ""); err != nil || a != rows[0] {
		t.Fatal("single device", a, err)
	}
}
