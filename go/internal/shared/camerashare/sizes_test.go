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

// Pictures of a size the camera does not list are scaled down from the
// smallest listed size that covers it, one of the same aspect ratio first.
func TestCoveringSize_IsTheSmallestListedSizeThatCoversPreferringTheSameAspect(t *testing.T) {
	listed := [][2]uint32{{1280, 720}, {1024, 768}, {1920, 1080}, {3840, 2160}}
	for _, tc := range []struct {
		width, height, w, h uint32
		ok                  bool
	}{
		{960, 540, 1280, 720, true},   // 1024x768 is smaller but not 16:9
		{800, 600, 1024, 768, true},   // the same 4:3
		{1000, 760, 1024, 768, true},  // no listed size of its shape: the smallest that covers
		{1600, 900, 1920, 1080, true}, // 1280x720 does not cover it
		{1280, 800, 1920, 1080, true}, // covered in both directions only by 1920x1080
		{1920, 1082, 0, 0, false},     // only a size above the bound of a node covers it
	} {
		if w, h, ok := CoveringSize(listed, tc.width, tc.height); w != tc.w || h != tc.h || ok != tc.ok {
			t.Errorf("CoveringSize(%dx%d) = %dx%d, %v; want %dx%d, %v", tc.width, tc.height, w, h, ok, tc.w, tc.h, tc.ok)
		}
	}
	if got := FormatSizes(listed); got != "1280x720,1024x768,1920x1080" {
		t.Errorf("FormatSizes = %q, want the sizes within the bound of a node", got)
	}
	if got := ParseSizes(FormatSizes(listed)); !reflect.DeepEqual(got, listed[:3]) {
		t.Errorf("ParseSizes = %v, want %v", got, listed[:3])
	}
	if got := ParseSizes(""); got != nil {
		t.Errorf("an empty value gave %v", got)
	}
}
