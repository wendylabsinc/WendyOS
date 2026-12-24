// Package graph groups ROS 2 publishers and subscribers by topic and middleware.
package graph

import (
	"strings"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// ros2HiddenGraphTopics are infrastructure topics every node touches; they
// are noise in a connectivity graph (rqt_graph hides them too).
var ros2HiddenGraphTopics = map[string]bool{
	"/rosout":           true,
	"/parameter_events": true,
}

// MixedRMW reports whether the graph carries nodes from more than
// one RMW, so node labels are RMW-tagged only on mixed-RMW devices (WDY-1594).
func MixedRMW(graph *agentpbv2.GetROS2GraphResponse) bool {
	seen := map[string]struct{}{}
	for _, n := range graph.GetNodes() {
		if n.GetRmw() != "" {
			seen[n.GetRmw()] = struct{}{}
		}
	}
	return len(seen) > 1
}

// NodeLabel renders a node label, appending its RMW tag when the graph
// spans multiple RMWs so identically-named nodes in different graphs are
// distinguishable.
func NodeLabel(node, rmw string, tagged bool) string {
	if tagged && rmw != "" {
		return node + " [" + ShortRMW(rmw) + "]"
	}
	return node
}

// EdgeKey identifies a pub/sub bucket by both topic and RMW so that
// publishers and subscribers are only paired within the same middleware
// (WDY-1712). When the graph is single-RMW, all edges carry Rmw: "" and
// therefore share the same key — identical to the pre-fix behaviour.
type EdgeKey struct{ Topic, RMW string }

// Edges builds (topic,rmw) → publishers and (topic,rmw) → subscribers
// maps from a graph response, skipping hidden infrastructure topics. Node
// labels carry an RMW tag when the graph spans multiple RMWs.
func Edges(graph *agentpbv2.GetROS2GraphResponse) (pubs, subs map[EdgeKey][]string) {
	tagged := MixedRMW(graph)
	pubs = make(map[EdgeKey][]string)
	subs = make(map[EdgeKey][]string)
	for _, e := range graph.GetPublishes() {
		if !ros2HiddenGraphTopics[e.GetTopic()] {
			k := EdgeKey{e.GetTopic(), e.GetRmw()}
			pubs[k] = append(pubs[k], NodeLabel(e.GetNode(), e.GetRmw(), tagged))
		}
	}
	for _, e := range graph.GetSubscribes() {
		if !ros2HiddenGraphTopics[e.GetTopic()] {
			k := EdgeKey{e.GetTopic(), e.GetRmw()}
			subs[k] = append(subs[k], NodeLabel(e.GetNode(), e.GetRmw(), tagged))
		}
	}
	return pubs, subs
}

// ShortRMW renders an RMW identifier compactly for display, e.g.
// "rmw_cyclonedds_cpp" -> "cyclonedds".
func ShortRMW(rmw string) string {
	return strings.TrimSuffix(strings.TrimPrefix(rmw, "rmw_"), "_cpp")
}
