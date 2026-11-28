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

func TestParseMode_ReadsAModeAsItIsWritten(t *testing.T) {
	for value, want := range map[string]Mode{
		"1280x720 YUYV, 30 fps":  {1280, 720, "YUYV", 30},
		"1920x1080 MJPG, 15 fps": {1920, 1080, "MJPG", 15},
		"640x480 Y16, 9 fps":     {640, 480, "Y16", 9},
	} {
		got, ok := ParseMode(value)
		if !ok || got != want || got.String() != value {
			t.Errorf("ParseMode(%q) = %+v, %v, written back as %q; want %+v", value, got, ok, got.String(), want)
		}
	}
	if got := (Mode{640, 480, "Y16 ", 9}).String(); got != "640x480 Y16, 9 fps" {
		t.Errorf("a padded fourcc is written %q", got)
	}
	if got := (Mode{1280, 720, "YUYV", 30}).Size(); got != "1280x720" {
		t.Errorf("Size = %q", got)
	}
	for _, value := range []string{"", "unreadable", "1280x720", "1280x720 YUYV", "1280x720 YUYV, 30", "1280 YUYV, 30 fps", "1280x720 , 30 fps", "widexhigh YUYV, 30 fps", "1280x720 YUYV, fast fps"} {
		if got, ok := ParseMode(value); ok {
			t.Errorf("ParseMode(%q) = %+v, want it refused", value, got)
		}
	}
}

func TestSizeSentences(t *testing.T) {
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
