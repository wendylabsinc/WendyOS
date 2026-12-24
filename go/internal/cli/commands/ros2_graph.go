package commands

import (
	"fmt"
	"sort"
	"strings"

	rosgraph "github.com/wendylabsinc/wendy/go/ros2/graph"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// renderROS2GraphASCII renders the node graph as one "publisher ──topic──▶
// subscriber" line per edge, with dangling publications, dangling subscriptions
// and genuinely isolated nodes listed afterwards (WDY-1333).
func renderROS2GraphASCII(graph *agentpbv2.GetROS2GraphResponse) string {
	pubs, subs := rosgraph.Edges(graph)

	keys := make([]rosgraph.EdgeKey, 0, len(pubs))
	for k := range pubs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Topic != keys[j].Topic {
			return keys[i].Topic < keys[j].Topic
		}
		return keys[i].RMW < keys[j].RMW
	})

	var b strings.Builder
	connected := make(map[string]bool)
	for _, k := range keys {
		for _, pub := range pubs[k] {
			if len(subs[k]) == 0 {
				fmt.Fprintf(&b, "[%s] ──%s──▶ (no subscribers)\n", pub, k.Topic)
				connected[pub] = true
				continue
			}
			for _, sub := range subs[k] {
				fmt.Fprintf(&b, "[%s] ──%s──▶ [%s]\n", pub, k.Topic, sub)
				connected[pub] = true
				connected[sub] = true
			}
		}
	}

	// Dangling *subscriptions* used to be invisible: the render only walked `pubs`,
	// so a topic with subscribers but no publisher produced no line at all, and its
	// subscribers then appeared under "Isolated nodes (no graph connections)" —
	// which is wrong, they do have a subscription. It is also the single most useful
	// thing a graph can tell you while debugging ("nothing is publishing what my
	// node is waiting for"), so it gets the mirror of the no-subscribers rendering.
	subOnlyKeys := make([]rosgraph.EdgeKey, 0, len(subs))
	for k := range subs {
		if len(pubs[k]) == 0 {
			subOnlyKeys = append(subOnlyKeys, k)
		}
	}
	sort.Slice(subOnlyKeys, func(i, j int) bool {
		if subOnlyKeys[i].Topic != subOnlyKeys[j].Topic {
			return subOnlyKeys[i].Topic < subOnlyKeys[j].Topic
		}
		return subOnlyKeys[i].RMW < subOnlyKeys[j].RMW
	})
	for _, k := range subOnlyKeys {
		for _, sub := range subs[k] {
			fmt.Fprintf(&b, "(no publishers) ──%s──▶ [%s]\n", k.Topic, sub)
			connected[sub] = true
		}
	}

	tagged := rosgraph.MixedRMW(graph)
	var isolated []string
	for _, node := range graph.GetNodes() {
		label := rosgraph.NodeLabel(ros2GraphNodeFQN(node), node.GetRmw(), tagged)
		if !connected[label] {
			isolated = append(isolated, label)
		}
	}
	sort.Strings(isolated)
	if len(isolated) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Isolated nodes (no graph connections):\n")
		for _, node := range isolated {
			fmt.Fprintf(&b, "  [%s]\n", node)
		}
	}
	if b.Len() == 0 {
		return "No ROS 2 nodes found.\n"
	}
	return b.String()
}

// renderROS2GraphDOT renders the node graph as Graphviz DOT, with nodes as
// boxes and topics as edge labels.
func renderROS2GraphDOT(graph *agentpbv2.GetROS2GraphResponse) string {
	pubs, subs := rosgraph.Edges(graph)

	var b strings.Builder
	b.WriteString("digraph ros2 {\n")
	b.WriteString("  rankdir=LR;\n")
	b.WriteString("  node [shape=box];\n")
	tagged := rosgraph.MixedRMW(graph)
	for _, node := range graph.GetNodes() {
		fmt.Fprintf(&b, "  %q;\n", rosgraph.NodeLabel(ros2GraphNodeFQN(node), node.GetRmw(), tagged))
	}
	// Every topic that appears on either side, so dangling publications and
	// dangling subscriptions are drawn rather than dropped — matching
	// renderROS2GraphASCII. Rendering only the intersection hid exactly the
	// case you draw a graph to find.
	keySet := make(map[rosgraph.EdgeKey]struct{}, len(pubs)+len(subs))
	for k := range pubs {
		keySet[k] = struct{}{}
	}
	for k := range subs {
		keySet[k] = struct{}{}
	}
	keys := make([]rosgraph.EdgeKey, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Topic != keys[j].Topic {
			return keys[i].Topic < keys[j].Topic
		}
		return keys[i].RMW < keys[j].RMW
	})
	for _, k := range keys {
		switch {
		case len(pubs[k]) == 0:
			// Subscribers with nothing publishing: hang them off a placeholder.
			placeholder := k.Topic + " (no publishers)"
			fmt.Fprintf(&b, "  %q [shape=plaintext];\n", placeholder)
			for _, sub := range subs[k] {
				fmt.Fprintf(&b, "  %q -> %q [label=%q, style=dashed];\n", placeholder, sub, k.Topic)
			}
		case len(subs[k]) == 0:
			placeholder := k.Topic + " (no subscribers)"
			fmt.Fprintf(&b, "  %q [shape=plaintext];\n", placeholder)
			for _, pub := range pubs[k] {
				fmt.Fprintf(&b, "  %q -> %q [label=%q, style=dashed];\n", pub, placeholder, k.Topic)
			}
		default:
			for _, pub := range pubs[k] {
				for _, sub := range subs[k] {
					fmt.Fprintf(&b, "  %q -> %q [label=%q];\n", pub, sub, k.Topic)
				}
			}
		}
	}
	b.WriteString("}\n")
	return b.String()
}

// ros2GraphNodeFQN joins a node's namespace and name into its
// fully-qualified graph name.
func ros2GraphNodeFQN(n *agentpbv2.ROS2Node) string {
	ns := n.GetNamespace()
	if ns == "" || ns == "/" {
		return "/" + n.GetName()
	}
	return ns + "/" + n.GetName()
}
