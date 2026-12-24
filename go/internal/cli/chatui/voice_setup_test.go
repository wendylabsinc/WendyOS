package chatui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

func TestVoiceSetupPrivateKeyAndEnvironmentReuse(t *testing.T) {
	u := &scriptedSetupUI{t: t, texts: []string{"", "fake-test-voice-key"}}
	var saved string
	key, err := setupVoice(context.Background(), "", u, func(key string) error { saved = key; return nil })
	if err != nil || key != "fake-test-voice-key" || saved != key || u.secretInputs != 2 {
		t.Fatalf("private setup failed: err=%v, secret prompts=%d", err, u.secretInputs)
	}
	if strings.Contains(strings.Join(u.notes, "\n"), key) {
		t.Fatal("voice key leaked into setup notes")
	}
	for _, choice := range []string{"keep-key", "cancel"} {
		u := &scriptedSetupUI{t: t, choices: []string{choice}}
		_, err := setupVoice(context.Background(), "fake-env-key", u, func(string) error {
			t.Fatal("keeping an environment key or canceling must not save it")
			return nil
		})
		if choice == "cancel" && !errors.Is(err, tui.ErrCancelled) {
			t.Fatalf("cancel returned %v", err)
		}
		if choice == "keep-key" && err != nil {
			t.Fatal(err)
		}
	}
}
