package pairing_test

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/pairing"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type recorder struct {
	pb.WendySensorPairingServiceClient
	writes int
}

func (r *recorder) AddSensorPairing(context.Context, *pb.AddSensorPairingRequest, ...grpc.CallOption) (*pb.AddSensorPairingResponse, error) {
	r.writes++
	return &pb.AddSensorPairingResponse{}, nil
}

func TestInjectedMembershipControlsPairingWithoutCLIConfig(t *testing.T) {
	client := new(recorder)
	source := models.DiscoveredDevice{}
	source.AssetID = 42
	source.OrgID = 8
	policy := pairing.Policy{}
	if _, err := policy.Add(t.Context(), client, source, "", nil); err == nil {
		t.Fatal("missing provider accepted")
	}
	allowed := false
	policy.OrgIDs = func() (map[int32]bool, error) { return map[int32]bool{8: allowed}, nil }
	if _, err := policy.Add(t.Context(), client, source, "", nil); err == nil || client.writes != 0 {
		t.Fatal("unauthorized write")
	}
	allowed = true
	if _, err := policy.Add(t.Context(), client, source, "", nil); err != nil || client.writes != 1 {
		t.Fatalf("authorized write count=%d err=%v", client.writes, err)
	}
}
