package hardware_test

import (
	"os/exec"
	"strings"
	"testing"
)

// Clients using an existing connection must not depend on enrollment,
// platform discovery, local radios or the agent process.
func TestConnectedClientsStayIndependent(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".", "../camera").CombinedOutput()
	if err != nil {
		t.Fatalf("listing dependencies: %v\n%s", err, output)
	}
	for line := range strings.Lines(string(output)) {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "github.com/wendylabsinc/wendy/")
		if !ok {
			continue
		}
		for _, root := range []string{"apps", "sdk", "go/internal/agent", "go/internal/cli", "go/internal/shared/ble", "go/internal/shared/discovery", "go/internal/shared/cloudenroll", "go/cmd", "go/android", "go/macos"} {
			if path == root || strings.HasPrefix(path, root+"/") {
				t.Errorf("unexpected connected client dependency: %s", path)
			}
		}
	}
}
