//go:build darwin || linux || windows

package commands

import "testing"

func TestInstallPlanSubcommandsAvailableOnBothAliases(t *testing.T) {
	root := NewRootCmd()
	for _, path := range [][]string{{"install", "plan"}, {"install", "verify"}, {"os", "install", "plan"}, {"os", "install", "verify"}} {
		cmd, remaining, err := root.Find(path)
		if err != nil || len(remaining) != 0 || cmd.Name() != path[len(path)-1] {
			t.Fatalf("missing command %v: %v", path, err)
		}
	}
}
