// Package mesh reads authenticated device topology and configures Wendy Net
// on caller-owned WendyOS and Wendy Lite connections.
package mesh

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sort"
)

// Reporter is the device identity verified independently by the connection.
type Reporter = certs.WendyIdentity

// ReadTopology reads one snapshot. observed must report the authenticated
// identity for this connection after the RPC, never a claim in the response.
// No topology is returned when authentication or consistency checks fail.
func ReadTopology(ctx context.Context, cc grpc.ClientConnInterface, observed func() (Reporter, bool)) (*pb.LocalMeshTopology, error) {
	if cc == nil || observed == nil {
		return nil, status.Error(codes.InvalidArgument, "mesh topology requires a connection and a verified identity source")
	}
	snapshot, err := pb.NewWendyLocalMeshAdminServiceClient(cc).GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
	if err != nil {
		return nil, err
	}
	peer, verified := observed()
	if !verified {
		return nil, status.Error(codes.Unauthenticated, "the identity of the device returning mesh topology could not be verified")
	}
	if err := litetopology.ValidateReporter(snapshot, peer); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// Carriers returns sorted, distinct known transport names for a reporter.
func Carriers(peers []*pb.LocalMeshPeerLink) []string {
	carriers := map[string]bool{}
	for _, peer := range peers {
		switch peer.GetTransport() {
		case "tcp", "ethernet", "infrastructure-wifi":
			carriers["LAN"] = true
		case "usb":
			carriers["USB"] = true
		case "ble":
			carriers["Bluetooth"] = true
		}
	}
	names := make([]string, 0, len(carriers))
	for name := range carriers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
