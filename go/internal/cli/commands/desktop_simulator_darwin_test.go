//go:build darwin && !ios

package commands

import (
	"fmt"

	"testing"
)

func TestDesktopSimulatorRecoveryUsesWrappedErrorTypes(t *testing.T) {
	if got := DesktopSimulatorRecovery(fmt.Errorf("start: %w", &robotSourceMismatchError{name: "g1", runtimeName: "G1"})); got != 1 {
		t.Fatalf("runtime recovery=%d", got)
	}
	if got := DesktopSimulatorRecovery(fmt.Errorf("start: %w", &robotAgentCapabilityError{name: "g1"})); got != 2 {
		t.Fatalf("agent recovery=%d", got)
	}
	if got := DesktopSimulatorRecovery(fmt.Errorf("pins a different runtime")); got != 0 {
		t.Fatal("inferred recovery from text")
	}
	if got := DesktopSimulatorRecovery(nil); got != 0 {
		t.Fatal("success has a recovery")
	}
}
