package commands

import "testing"

func TestStagedFilePathRejectsWindowsPaths(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		`C:/escape`, `C:escape`, `\\server\share\file`, `ros2\bag\file`,
		`ros2/..\escape`, `ros2/NUL`, `ros2/file:stream`,
	} {
		if got, err := stagedFilePath(root, rel); err == nil {
			t.Errorf("stagedFilePath(%q, %q) = %q, want an error", root, rel, got)
		}
	}
}
