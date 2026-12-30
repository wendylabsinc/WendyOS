//go:build linux

package supervisor

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestAfterRunPersistsRecoveryBudgetForCurrentBoot(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	approved := Decision{Role: RoleApproved, SHA256: "approved"}
	boot := "boot-a"
	supervisor := &Supervisor{
		cfg:  Config{Store: store},
		deps: Deps{BootID: func() string { return boot }, Log: zap.NewNop()},
	}
	initial := State{
		Approved: &Agent{SHA256: approved.SHA256},
		Failures: []Failure{
			{SHA256: approved.SHA256, BootID: boot, Count: 2},
			{SHA256: "another-release", BootID: boot, Count: 1},
		},
	}
	if err := SaveState(store.StatePath(), initial); err != nil {
		t.Fatal(err)
	}

	load := func() State {
		t.Helper()
		state, err := LoadState(store.StatePath())
		if err != nil {
			t.Fatal(err)
		}
		if state.Approved == nil || state.Approved.SHA256 != approved.SHA256 {
			t.Fatalf("retry changed the approved release: %+v", state.Approved)
		}
		return state
	}

	supervisor.afterRun(approved, runResult{exit: Exit{Ran: time.Second}})
	if count := load().FailureCount(approved.SHA256, boot); count != 2 {
		t.Fatalf("clean exit consumed retry budget: %d", count)
	}
	missedHealth := runResult{exit: Exit{Stopped: true, Ran: time.Second}, livenessDead: true}
	supervisor.afterRun(approved, missedHealth)
	state := load()
	if count := state.FailureCount(approved.SHA256, boot); count != 3 {
		t.Fatalf("same-boot health failure count: got %d, want 3", count)
	}
	if count := state.FailureCount("another-release", boot); count != 1 {
		t.Fatalf("same-boot failure changed another release's count: %d", count)
	}

	boot = "boot-b"
	supervisor.afterRun(approved, missedHealth)
	state = load()
	if len(state.Failures) != 1 || state.FailureCount(approved.SHA256, boot) != 1 {
		t.Fatalf("new boot did not start a fresh persisted budget: %+v", state.Failures)
	}
}
