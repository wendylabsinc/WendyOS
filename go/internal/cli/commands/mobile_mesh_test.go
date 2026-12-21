package commands

import (
	"slices"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestMeshSummaryCarriersNamesInterfaceLinks(t *testing.T) {
	peers := []*pb.LocalMeshPeerLink{
		{Transport: "infrastructure-wifi"}, {Transport: "ethernet"}, {Transport: "tcp"},
		{Transport: "usb"}, {Transport: "ble"},
	}
	if got := meshSummaryCarriers(peers); !slices.Equal(got, []string{"Bluetooth", "LAN", "USB"}) {
		t.Fatalf("carriers = %v", got)
	}
	if got := meshSummaryCarriers(peers[:1]); !slices.Equal(got, []string{"LAN"}) {
		t.Fatalf("Wi-Fi link alone = %v", got)
	}
}
