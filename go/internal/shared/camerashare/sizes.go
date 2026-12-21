package camerashare

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxNodeWidth and MaxNodeHeight bound the size a camera entitlement can
// state for its node.
const MaxNodeWidth, MaxNodeHeight = 1920, 1080

// SizeAboveLimit is why a stated size above the bound is not served.
var SizeAboveLimit = fmt.Sprintf("a camera node is at most %dx%d", MaxNodeWidth, MaxNodeHeight)

// SizeNotCovered and OwnFramesNotScaled are why the command line expects a
// stated size the camera does not list not to be served, from the sizes the
// camera's row lists. The node's status has the agent's own reason.
const (
	SizeNotCovered     = "the camera lists neither it nor a larger size to scale pictures down from"
	OwnFramesNotScaled = "the camera does not list it, and its own frames are not scaled"
)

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

// DescribeScaledToSize says that a node's pictures are scaled down to the
// size its app states from the size the camera is captured at for it, because
// the camera does not list the stated one.
func DescribeScaledToSize(capture, size string) string {
	return fmt.Sprintf("pictures scaled down from %s, the size the camera is captured at because it does not list %s", capture, size)
}

// KeySizes is the row key under which a shared camera's sizes are listed, in
// the format the agent captures it in and within the bound of a node, written
// "640x480,1280x720". Pictures of a size that is not among them are scaled
// down from the one CoveringSize picks.
const KeySizes = "share_sizes"

// FormatSizes writes sizes as a KeySizes value, leaving out those above the
// bound of a node.
func FormatSizes(listed [][2]uint32) string {
	var names []string
	for _, m := range listed {
		if m[0] != 0 && m[1] != 0 && m[0] <= MaxNodeWidth && m[1] <= MaxNodeHeight {
			names = append(names, fmt.Sprintf("%dx%d", m[0], m[1]))
		}
	}
	return strings.Join(names, ",")
}

// ParseSizes reads a KeySizes value.
func ParseSizes(value string) [][2]uint32 {
	var listed [][2]uint32
	for _, name := range strings.Split(value, ",") {
		width, height, _ := strings.Cut(name, "x")
		w, errW := strconv.ParseUint(width, 10, 32)
		h, errH := strconv.ParseUint(height, 10, 32)
		if errW == nil && errH == nil && w != 0 && h != 0 {
			listed = append(listed, [2]uint32{uint32(w), uint32(h)})
		}
	}
	return listed
}

// CoveringSize picks the size a camera is captured at for pictures of a size
// it does not list: the smallest it lists, within the bound of a node, that is
// at least as wide and as high, and among those one of the same aspect ratio
// to within 1 percent when there is one. ok is false when none covers it.
func CoveringSize(listed [][2]uint32, width, height uint32) (w, h uint32, ok bool) {
	sameShape := false
	for _, m := range listed {
		if m[0] < width || m[1] < height || m[0] > MaxNodeWidth || m[1] > MaxNodeHeight {
			continue
		}
		shape := sameAspect(m[0], m[1], width, height)
		pixels, best := uint64(m[0])*uint64(m[1]), uint64(w)*uint64(h)
		smaller := pixels < best || (pixels == best && m[0] < w)
		if !ok || (shape && !sameShape) || (shape == sameShape && smaller) {
			w, h, ok, sameShape = m[0], m[1], true, shape
		}
	}
	return w, h, ok
}

func sameAspect(aw, ah, bw, bh uint32) bool {
	x, y := uint64(aw)*uint64(bh), uint64(bw)*uint64(ah)
	if x < y {
		x, y = y, x
	}
	return (x-y)*100 <= y
}

// DescribeLargerNode says that a node is larger than its app's own size app,
// because another app on the camera asked for more.
func DescribeLargerNode(node, app string) string {
	return fmt.Sprintf("larger than this app's %s because another app on the camera asked for %s", app, node)
}
