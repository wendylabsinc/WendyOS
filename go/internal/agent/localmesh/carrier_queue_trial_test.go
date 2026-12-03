package localmesh

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNANQueueTrialChangesAdmissionWithoutReplacingNode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue-wait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := &Node{waitNAN: true}
	if !n.waitOnNAN() {
		t.Fatal("startup flag should apply with no live control")
	}
	if err := os.WriteFile(path, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	n.waitNANTrial = startNANQueueTrial(ctx, path, n.waitNAN)
	if n.waitOnNAN() {
		t.Fatal("control file should override the startup flag")
	}
	if err := os.WriteFile(path, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); !n.waitOnNAN(); {
		if time.Now().After(deadline) {
			t.Fatal("live queue setting did not change")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(path, []byte("other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if n.waitNANTrial.refresh(path) || !n.waitOnNAN() {
		t.Fatal("an invalid setting should preserve the current mode")
	}
}
