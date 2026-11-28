package camerashare

import (
	"reflect"
	"testing"
)

func TestSizes_AreReadBackAsWritten(t *testing.T) {
	sizes := []SizeAtRate{{640, 480, 30}, {1280, 720, 30}, {1920, 1080, 15}}
	value := FormatSizes(sizes)
	if want := "640x480@30, 1280x720@30, 1920x1080@15"; value != want {
		t.Fatalf("FormatSizes = %q, want %q", value, want)
	}
	if got := ParseSizes(value); !reflect.DeepEqual(got, sizes) {
		t.Fatalf("ParseSizes(%q) = %v, want %v", value, got, sizes)
	}
	if got := ParseSizes("640x480@30, wide, 0x480@30, 1280x720, 1920x1080@15"); !reflect.DeepEqual(got, []SizeAtRate{{640, 480, 30}, {1920, 1080, 15}}) {
		t.Fatalf("entries that cannot be read were kept: %v", got)
	}
	if got := ParseSizes(""); got != nil {
		t.Fatalf("ParseSizes of nothing = %v", got)
	}
}

func TestModeAt_KeepsTheLayoutAndTakesTheSizeAndRate(t *testing.T) {
	for mode, want := range map[string]string{
		"1280x720 YUYV, 30 fps": "1920x1080 YUYV, 15 fps",
		"1280x720 MJPG, 30 fps": "1920x1080 MJPG, 15 fps",
		"640x480 H264, 60 fps":  "1920x1080 H264, 15 fps",
		"unreadable":            "unreadable",
	} {
		if got := ModeAt(mode, SizeAtRate{1920, 1080, 15}); got != want {
			t.Errorf("ModeAt(%q) = %q, want %q", mode, got, want)
		}
	}
}

func TestSizeSentences(t *testing.T) {
	if got := SizeOfMode("1280x720 YUYV, 30 fps"); got != "1280x720" {
		t.Errorf("SizeOfMode = %q", got)
	}
	if got, want := DescribeSizeServed("640x480", "1920x1080", SizeSharedWith([]string{"cv-a", "cv-b"}, "1920x1080")),
		"asked for size 640x480; serving 1920x1080 because the camera is shared with cv-a, cv-b at 1920x1080, and a camera is captured at one size; "+
			"for another size, remove cv-a, cv-b, deploy this app, then deploy them again"; got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got, want := DescribeSizeServed("", "1920x1080", SizeSharedWith([]string{"cv-a"}, "1920x1080")),
		"serving size 1920x1080 because the camera is shared with cv-a at 1920x1080, and a camera is captured at one size; "+
			"for another size, remove cv-a, deploy this app, then deploy cv-a again"; got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	for want, sizes := range map[string][]SizeAtRate{
		"a node of this camera can be made at 640x480":                        {{640, 480, 30}},
		"a node of this camera can be made at 640x480 or 1280x720":            {{640, 480, 30}, {1280, 720, 30}},
		"a node of this camera can be made at 640x480, 1280x720 or 1920x1080": {{640, 480, 30}, {1280, 720, 30}, {1920, 1080, 15}},
	} {
		if got := SizeNotAmong(sizes); got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
}
