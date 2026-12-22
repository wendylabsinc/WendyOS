package discovery

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

func TestNearbyFiltersNonAgentPaths(t *testing.T) {
	rows := []models.LANDevice{
		{DisplayName: "a", IPAddress: "192.168.1.4", Port: 50051},
		{DisplayName: "a", IPAddress: "192.168.1.5", Port: 50051},
		{DisplayName: "serial", IPAddress: "192.168.1.6", Port: 50051, WendyLite: true},
		{DisplayName: "mesh", IPAddress: "192.168.1.7", Port: 50051, Mesh: true},
		{DisplayName: "loopback", IPAddress: "127.0.0.1", Port: 50051},
	}
	got := project(rows)
	if len(got) != 2 || got[0].ID == got[1].ID || got[0].Name != got[1].Name {
		t.Fatalf("sightings: %+v", got)
	}
	if !slices.Equal(got[0].Addresses, []netip.AddrPort{netip.MustParseAddrPort("192.168.1.4:50051"), netip.MustParseAddrPort("192.168.1.4:50052")}) {
		t.Fatal(got[0])
	}
}
