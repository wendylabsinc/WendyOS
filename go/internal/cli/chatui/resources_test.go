package chatui

import (
	"context"
	"encoding/json"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/chat"
	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
)

func TestWendyDataSkillAvailableThroughProfileTools(t *testing.T) {
	const skillRoot = "skills/wendy-data"
	files := map[string]string{}
	err := fs.WalkDir(assets.FS, skillRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".md") {
			body, err := assets.FS.ReadFile(path)
			if err != nil {
				return err
			}
			files[strings.TrimPrefix(path, "skills/")] = string(body)
		}
		return nil
	})
	if err != nil || files["wendy-data/SKILL.md"] == "" {
		t.Fatalf("Wendy Data skill is missing from the embedded bundle: %v", err)
	}

	for _, tc := range []struct {
		profile string
		allowed bool
	}{
		{"general", true},
		{"developer", true},
		{"debugger", true},
		{"simulation", true},
		{"device-sensors", true},
		{"fleet", false},
		{"device-reasoning", false},
		{"device-control", false},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			profile, err := chat.ResolveProfile(tc.profile)
			if err != nil {
				t.Fatal(err)
			}
			tools := &chat.ProfileTools{Resources: assets.FS, Profile: profile}
			listed, err := tools.Execute(context.Background(), chat.ToolCall{Name: "profile_skill", Arguments: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			for path, expected := range files {
				if slices.Contains(strings.Split(listed, "\n"), path) != tc.allowed {
					t.Errorf("unexpected listing for %s", path)
				}
				arguments, err := json.Marshal(map[string]string{"path": path})
				if err != nil {
					t.Fatal(err)
				}
				body, err := tools.Execute(context.Background(), chat.ToolCall{Name: "profile_skill", Arguments: arguments})
				if !tc.allowed {
					if err == nil {
						t.Errorf("read restricted skill %s", path)
					}
					continue
				}
				if err != nil || body != expected {
					t.Errorf("could not read the embedded content of %s: %v", path, err)
				}
			}
		})
	}
}
