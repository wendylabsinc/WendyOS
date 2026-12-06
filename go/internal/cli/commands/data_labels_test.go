package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type labelClient struct {
	agentpbv2.DataServiceClient
	plan string
}

func (c labelClient) CampaignInspect(context.Context, *agentpbv2.DataCampaignInspectRequest, ...grpc.CallOption) (*agentpbv2.DataCampaign, error) {
	return &agentpbv2.DataCampaign{Revision: "deployed", PlanJson: []byte(c.plan)}, nil
}

func TestDataLabelsShowsLatestCameraSnapshot(t *testing.T) {
	client := labelClient{plan: `{"inference":{"task":"grounded-segmentation"},"inference_status":{"state":"running","sources":{"dock":"detecting","front":"detecting"},"latest_labels":{"dock":{"detections":[]},"front":{"sample_id":9,"detections":[{"label":"pallet","score":0.89}]}}}}`}
	var out bytes.Buffer
	if err := showCameraLabels(t.Context(), client, "cartons", &out, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no matching objects") || !strings.Contains(out.String(), "pallet 89%") {
		t.Fatal(out.String())
	}
	out.Reset()
	if err := showCameraLabels(t.Context(), client, "cartons", &out, false, true); err != nil {
		t.Fatal(err)
	}
	var snapshot labelSnapshot
	if err := json.Unmarshal(out.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Revision != "deployed" || snapshot.Cameras["front"].SampleID != 9 {
		t.Fatal(snapshot)
	}
	client.plan = `{"inference":{"task":"object-detection"}}`
	if err := showCameraLabels(t.Context(), client, "cartons", &out, false, true); err == nil {
		t.Fatal("accepted unrelated campaign")
	}
}
