package meshtopology

import (
	"testing"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

// Cross-check the actual nanopb wire vectors in the Lite direct-link tests.
// Lite writes definitions before rows. Receivers cannot depend on tag order.
func TestLiteDirectLinks(t *testing.T) {
	src := device(1)
	endpoint := meshid.NewDevice(tenant, uuid.UUID{7})
	decode := func(wire []byte) Report {
		t.Helper()
		frame := new(pb.TopologyFrame)
		if err := proto.Unmarshal(wire, frame); err != nil {
			t.Fatal(err)
		}
		graph, ok, err := NewDecoder(tenant, src, false).Apply(frame)
		if err != nil || !ok {
			t.Fatal(err)
		}
		return graph.Reports[src]
	}
	empty := decode([]byte{0x38, 1, 0x42, 1, 0})
	if empty.Status != Current || len(empty.Links) != 0 {
		t.Fatal(empty)
	}
	parallel := decode([]byte{0x5a, 18, 0x0a, 16, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x38, 1, 0x42, 5, 16, 1, 17, 1, 98})
	if len(parallel.Links) != 2 || parallel.Links[0].Peer != endpoint || parallel.Links[1].Peer != endpoint ||
		parallel.Links[0].Transport != "infrastructure-wifi" || parallel.Links[1].Transport != "ble" ||
		parallel.Links[0].Cost != 128 || parallel.Links[1].Cost != 4096 {
		t.Fatal(parallel)
	}
	mixed := decode([]byte{0x5a, 41, 0x0a, 16, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x12, 21, 0x0a, 1, 'a', 0x12, 16, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x38, 1, 0x42, 5, 16, 1, 17, 2, 98})
	if len(mixed.Links) != 2 || mixed.Links[0].Peer != endpoint || !mixed.Links[1].Peer.IsOperator() ||
		mixed.Links[1].Peer.UUID() != (uuid.UUID{9}) {
		t.Fatal(mixed)
	}
}
