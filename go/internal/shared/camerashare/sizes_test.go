package camerashare

import (
	"reflect"
	"testing"
)

// The command line reads each app's format and size back out of the share
// state the agent writes, whatever the apps' notes hold.
func TestNodesInState_ReadsEachAppsFormatAndSize(t *testing.T) {
	state := "cv-a [format native, stamp frame" + DescribeSize("1920x1080") + "] (reading), " +
		"cv-b [format h264, stamp time, preset fast, size 640x480] (idle; a note, with [brackets] (and more), cv-x [format pixels), " +
		"cv-c [format pixels, stamp time] (idle; " + DescribeScaledDown("1920x1080") + ")"
	want := []AppNode{{"cv-a", "native", "1920x1080"}, {"cv-b", "h264", "640x480"}, {"cv-c", "pixels", ""}}
	if got := NodesInState(state); !reflect.DeepEqual(got, want) {
		t.Errorf("NodesInState = %+v\nwant           %+v", got, want)
	}
	if got := NodesInState(""); got != nil {
		t.Errorf("an empty state gave %+v", got)
	}
}
