package camerashare

import (
	"fmt"
	"regexp"
)

// MaxNodeWidth and MaxNodeHeight bound the size a camera entitlement can
// state for its node.
const MaxNodeWidth, MaxNodeHeight = 1920, 1080

// SizeAboveLimit is why a stated size above the bound is not served.
var SizeAboveLimit = fmt.Sprintf("a camera node is at most %dx%d", MaxNodeWidth, MaxNodeHeight)

// DescribeSize names, among an app's settings in a KeyState value, the size
// its entitlement states for the camera: ", size 1920x1080". An app whose
// entry has none is at the size of KeyMode.
func DescribeSize(size string) string { return ", size " + size }

// AppNode is what a KeyState value says of one app's node: the format it
// carries, and the size its app states, "" for one at the size of KeyMode.
type AppNode struct{ App, Format, Size string }

var stateNode = regexp.MustCompile(`(?:^|, )(\S+) \[format ([a-z0-9]+), stamp [a-z]+(?:, preset [a-z]+)?(?:, size ([0-9]+x[0-9]+))?\] \(`)

// NodesInState reads each app's node out of a KeyState value.
func NodesInState(state string) []AppNode {
	var nodes []AppNode
	for _, m := range stateNode.FindAllStringSubmatch(state, -1) {
		nodes = append(nodes, AppNode{App: m[1], Format: m[2], Size: m[3]})
	}
	return nodes
}

// DescribeSizeServedInstead says that an app is at another size than its
// entitlement states, with the reason.
func DescribeSizeServedInstead(asked, served, why string) string {
	return fmt.Sprintf("asked for size %s; serving %s because %s", asked, served, why)
}

// DescribeScaledDown says that a node's pictures are scaled down from the
// larger size the camera is captured at for another app.
func DescribeScaledDown(capture string) string {
	return fmt.Sprintf("pictures scaled down from the %s the camera is captured at for another app", capture)
}

// DescribeLargerNode says that a node is larger than its app's own size app,
// because another app on the camera asked for more.
func DescribeLargerNode(node, app string) string {
	return fmt.Sprintf("larger than this app's %s because another app on the camera asked for %s", app, node)
}
