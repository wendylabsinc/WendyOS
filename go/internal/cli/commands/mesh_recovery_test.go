package commands

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMeshWorkerRetiresAfterLocalRebuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wendy")
	if err := os.WriteFile(path, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	initial, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !meshWorkerBinaryCurrent(path, initial) {
		t.Fatal("unchanged executable retired worker")
	}
	if err := os.WriteFile(path+".new", []byte("new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	if meshWorkerBinaryCurrent(path, initial) {
		t.Fatal("worker survived replacement by a rebuilt CLI")
	}
}
