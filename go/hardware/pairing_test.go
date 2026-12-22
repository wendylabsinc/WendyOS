package hardware_test

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/hardware"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type pairingRecorder struct {
	pb.WendySensorPairingServiceClient
	request *pb.AddSensorPairingRequest
}

func (r *pairingRecorder) AddSensorPairing(_ context.Context, req *pb.AddSensorPairingRequest, _ ...grpc.CallOption) (*pb.AddSensorPairingResponse, error) {
	r.request = req
	return &pb.AddSensorPairingResponse{}, nil
}
func TestPairSensorPreservesSourceIdentity(t *testing.T) {
	client := new(pairingRecorder)
	source := hardware.SensorSource{Name: "test", Lite: true}
	if _, err := hardware.PairSensor(t.Context(), client, source, nil); err == nil || client.request != nil {
		t.Fatal("unenrolled source reached the device")
	}
	source.Principal = "spiffe://wendy.sh/tenant/11111111-2222-4333-8444-555555555555/device/sensor"
	source.MTLS = true
	got, err := hardware.PairSensor(t.Context(), client, source, []string{"temp"})
	if err != nil {
		t.Fatal(err)
	}
	if client.request.GetSourceAddress() != "" || client.request.GetSourcePrincipalUri() != source.Principal || got.GetSourcePrincipalUri() != source.Principal || got.GetTransport() != "wendycom" {
		t.Fatalf("request=%v pairing=%v", client.request, got)
	}
}
