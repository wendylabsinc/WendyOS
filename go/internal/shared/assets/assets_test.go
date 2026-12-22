package assets

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestOfflineBundle(t *testing.T) {
	if err := fstest.TestFS(FS, "docs/integrations/ros2.mdx", "skills/wendy/SKILL.md", "mcp-skills/wendy/SKILL.md", "chatgpt-plugin/skills/wendy/SKILL.md"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docs/index.mdx", "docs/videos", "docs/images", "docs/../skills/wendy/SKILL.md"} {
		if _, err := fs.Stat(FS, name); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
