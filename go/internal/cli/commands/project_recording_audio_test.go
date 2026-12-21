package commands

import (
	"strings"
	"testing"
)

func TestProjectRecordingAudioFlags(t *testing.T) {
	_, path := projectTestSetup(t, `{"appId":"dev.wendy.room-transcripts","entitlements":[{"type":"episode-write"}]}`)
	for _, action := range []string{"add", "edit"} {
		help, err := projectTestCommand(t, action, "recording-audio", "--help")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(help, "--microphones") || strings.Contains(help, "Allowed cameras") || strings.Contains(help, "empty for all") {
			t.Fatalf("unexpected microphone help %s", help)
		}
	}
	output, err := projectTestCommand(t, "add", "recording-audio", "--file", path,
		"--campaign", "room", "--revision", strings.Repeat("a", 64),
		"--microphones", "audio:alsa_input.usb-one,audio:alsa_input.usb-two")
	if err != nil || !strings.Contains(readProjectTestFile(t, path), "audio:alsa_input.usb-two") {
		t.Fatalf("cannot configure recording-audio: %s (%v)", output, err)
	}
}
