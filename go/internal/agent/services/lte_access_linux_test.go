//go:build linux

package services

import (
	"os"
	"testing"
)

func TestReadProcParent(t *testing.T) {
	if ppid, err := readProcParent(int32(os.Getpid())); err != nil || ppid != int32(os.Getppid()) {
		t.Fatalf("readProcParent = %d, %v; want %d", ppid, err, os.Getppid())
	}
}
