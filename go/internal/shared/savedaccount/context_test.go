package savedaccount

import (
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestDefaultRepairsOnlyAnObsoleteSelection(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	// A lone saved account is selected automatically on load.
	if err := config.Save(&config.Config{CurrentContext: "gone", Auth: []config.AuthConfig{{Name: "first"}, {Name: "second"}}}); err != nil {
		t.Fatal(err)
	}
	current, cleared, err := Default()
	if err != nil || current != nil || cleared != "gone" {
		t.Fatalf("repair cleared %q, error %v", cleared, err)
	}
	current, cleared, err = Default()
	if err != nil || current != nil || cleared != "" {
		t.Fatalf("unexpected fallback or repeat repair, cleared %q, error %v", cleared, err)
	}
	cfg, err := config.Load()
	if err != nil || cfg.CurrentContext != "" || len(cfg.Auth) != 2 || cfg.Auth[0].Name != "first" || cfg.Auth[1].Name != "second" {
		t.Fatal("repair must clear the selection and keep both saved accounts")
	}
}

func TestRenameRejectsInvalidEditsWithoutSaving(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	if _, err := Rename(nil, "new"); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("signed-out rename returned %v", err)
	}
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{{Name: "first"}, {Name: "second"}}}); err != nil {
		t.Fatal(err)
	}
	first, missing := "first", "missing"
	for _, tc := range []struct {
		source *string
		name   string
		want   string
	}{
		{nil, "new", "no current context to rename; pass both the old and new name"},
		{&first, "", "new context name must not be empty"},
		{&first, "first", `context is already named "first"`},
		{&first, "second", `a context named "second" already exists`},
		{&missing, "new", `no auth context named "missing"`},
	} {
		if _, err := Rename(tc.source, tc.name); err == nil || err.Error() != tc.want {
			t.Fatalf("rename returned %v, want %q", err, tc.want)
		}
	}
	cfg, err := config.Load()
	if err != nil || cfg.CurrentContext != "" || len(cfg.Auth) != 2 || cfg.Auth[0].Name != "first" || cfg.Auth[1].Name != "second" {
		t.Fatal("rejected rename changed saved contexts")
	}
}
