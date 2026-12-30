package graph_test

import (
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/ros2/graph"
	"testing"
)

func TestEdgesKeepMiddlewareBoundaries(t *testing.T) {
	publishers, subscribers := graph.Edges(&pb.GetROS2GraphResponse{
		Publishes:  []*pb.GetROS2GraphResponse_Edge{{Topic: "/chatter", Rmw: "a"}, {Topic: "/rosout", Rmw: "a"}},
		Subscribes: []*pb.GetROS2GraphResponse_Edge{{Topic: "/chatter", Rmw: "b"}},
	})
	k := graph.EdgeKey{Topic: "/chatter", RMW: "a"}
	if len(publishers) != 1 || len(publishers[k]) != 1 || len(subscribers) != 1 || len(subscribers[k]) != 0 {
		t.Fatal(publishers, subscribers)
	}
}
