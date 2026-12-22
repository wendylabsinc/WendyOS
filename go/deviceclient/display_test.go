package deviceclient

import (
	"encoding/json"
	"testing"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestDisplayAssetsExposeOnlySelectableIdentities(t *testing.T) {
	rows := []*cloudpb.Asset{nil, {Name: "missing"}, {Id: "a", Name: "test"}, {Id: "b", Name: "test"}}
	b, err := json.Marshal(displayAssets(rows))
	if err != nil || string(b) != `[{"id":"a","name":"test"},{"id":"b","name":"test"}]` {
		t.Fatalf("display inventory %s: %v", b, err)
	}
}
