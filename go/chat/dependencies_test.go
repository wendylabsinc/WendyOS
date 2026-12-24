package chat_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestAgentLibrariesIndependentOfTerminal(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", ".", "../agentservice", "../modelruntime", "../modelhub")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, output)
	}
	for line := range strings.Lines(string(output)) {
		for _, path := range []string{"github.com/wendylabsinc/wendy/go/internal/cli/", "github.com/wendylabsinc/wendy/go/cmd/", "github.com/charmbracelet/bubbletea"} {
			if strings.HasPrefix(line, path) {
				t.Errorf("library depends on %s", line)
			}
		}
	}
}
