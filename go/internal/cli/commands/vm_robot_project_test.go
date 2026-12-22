package commands

import (
	"io"
	"strings"
	"testing"
)

func TestSceneProjectCommandsRequireExplicitVM(t *testing.T) {
	cmd := newVMRobotProjectCmd()
	cmd.SetArgs([]string{"link", t.TempDir()})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "vm") {
		t.Fatalf("link accepted missing explicit VM: %v", err)
	}
}
