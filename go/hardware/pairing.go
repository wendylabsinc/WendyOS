package hardware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Pairing describes a source or network camera shown by a pairing picker.
type Pairing struct {
	ID, Name, Address, Detail  string
	CameraID                   uint32
	Paired, Connected, CanPair bool
}
type Pairings struct {
	Items   []Pairing
	Warning string
}

// SavedSensors queries only saved sources. No local or remote discovery occurs.
func SavedSensors(ctx context.Context, client pb.WendySensorPairingServiceClient) (Pairings, error) {
	r, err := client.ListSensorPairings(ctx, &pb.ListSensorPairingsRequest{})
	if err != nil {
		return Pairings{}, err
	}
	var out Pairings
	for _, source := range r.GetPairings() {
		id := source.GetSourcePrincipalUri()
		if id == "" && source.GetSourceAssetId() > 0 {
			id = fmt.Sprintf("asset:%d", source.GetSourceAssetId())
		}
		name := strings.TrimSpace(source.GetName())
		if id != "" && name != "" {
			out.Items = append(out.Items, Pairing{ID: id, Name: name, Paired: true, Connected: source.GetConnected()})
		}
	}
	return out, nil
}

// SensorSource contains the identity and capabilities discovered on the
// consumer's network. Never pass a user-entered address to the agent.
type SensorSource struct {
	AssetID, OrgID            int32
	Principal, Name           string
	Lite, MTLS, SensorCapable bool
}

func (s SensorSource) Transport() string {
	if s.Lite {
		return "wendycom"
	}
	if s.MTLS && s.SensorCapable {
		return "grpc"
	}
	return "tcp"
}

// PairSensor pairs an already-authorized source. The caller must verify
// membership in the source organization or tenant before invoking it.
// The consumer resolves the source by identity on every reconnect.
func PairSensor(ctx context.Context, client pb.WendySensorPairingServiceClient, source SensorSource, sensors []string) (*pb.SensorPairing, error) {
	if source.AssetID <= 0 && (source.Principal == "" || !source.MTLS) {
		return nil, errors.New("an enrolled sensor identity is required")
	}
	if source.AssetID > 0 {
		source.Principal = ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := client.AddSensorPairing(ctx, &pb.AddSensorPairingRequest{SourceAssetId: source.AssetID, SourcePrincipalUri: source.Principal, Name: source.Name, SensorAllowlist: sensors, Transport: source.Transport()})
	if err != nil {
		return nil, err
	}
	if pairing := r.GetPairing(); pairing != nil {
		return pairing, nil
	}
	return &pb.SensorPairing{SourceAssetId: source.AssetID, SourcePrincipalUri: source.Principal, OrgId: source.OrgID, Name: source.Name, SensorAllowlist: sensors, Transport: source.Transport()}, nil
}

// ForgetSensor removes a saved source even when it is offline.
func ForgetSensor(ctx context.Context, client pb.WendySensorPairingServiceClient, assetID int32, principal string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := client.RemoveSensorPairing(ctx, &pb.RemoveSensorPairingRequest{SourceAssetId: assetID, SourcePrincipalUri: principal})
	return err
}
