package ipcam

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestLoopbackAddMismatchCleanupAndRetryClassification(t *testing.T) {
	for _, cleanupErr := range []error{nil, errors.New("remove busy")} {
		removed := -1
		err := finishLoopbackAdd(255, 2, nil, func() error { t.Fatal("unexpected validation"); return nil }, func(nr int) error { removed = nr; return cleanupErr })
		if removed != 2 {
			t.Fatalf("removed %d, want actual returned 2", removed)
		}
		if cleanupErr == nil {
			if !errors.Is(err, ErrLoopbackNumberUnavailable) {
				t.Fatalf("not retryable: %v", err)
			}
		} else {
			if !errors.Is(err, cleanupErr) || errors.Is(err, ErrLoopbackNumberUnavailable) || strings.Contains(err.Error(), "removed the unexpected") {
				t.Fatalf("unsafe cleanup result: %v", err)
			}
		}
	}
}

func TestLoopbackAddExistingNodeMustBeVerifiedWithoutRemoval(t *testing.T) {
	for _, identityErr := range []error{nil, ErrLoopbackNumberUnavailable, os.ErrPermission} {
		checked := false
		err := finishLoopbackAdd(252, 0, os.ErrExist, func() error { checked = true; return identityErr }, func(int) error { t.Fatal("removed an existing node"); return nil })
		if !checked || !errors.Is(err, identityErr) {
			t.Fatalf("validation=%v err=%v", checked, err)
		}
	}
	err := finishLoopbackAdd(251, 251, nil, func() error { t.Fatal("unexpected validation"); return nil }, func(int) error { t.Fatal("removed exact node"); return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoopbackIdentityIncludesModeAndTruncatedByteLabel(t *testing.T) {
	long := "Wendy thermal preview " + strings.Repeat("é", 10)
	for _, tc := range []struct {
		name, label string
		nr          int
		caps        int32
		ok          bool
	}{
		{"owned", long[:31], 250, 1, true},
		{"foreign", "another camera", 250, 1, false},
		{"wrong number", long[:31], 249, 1, false},
		{"wrong mode", long[:31], 250, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLoopbackIdentity(250, long, 1, tc.nr, tc.label, tc.caps)
			if (err == nil) != tc.ok {
				t.Fatalf("identity %v", err)
			}
		})
	}
}

func TestLoopbackExistingFastPathsVerifyOwner(t *testing.T) {
	h := newLoopbackHarness()
	h.controlExists = true
	h.nodes[250] = true
	l, _ := newTestLoopback(t, h)
	calls := 0
	l.deps.validateNode = func(nr int, label string, caps int32) error {
		calls++
		if nr != 250 || label != "expected" {
			t.Fatal("wrong identity")
		}
		return ErrLoopbackNumberUnavailable
	}
	for _, ensure := range []func() error{
		func() error { return l.EnsureNode(context.Background(), 250, "expected") },
		func() error { return l.EnsureAuxNode(context.Background(), 250, "expected") },
		func() error { return l.EnsureShareNode(context.Background(), 250, "expected") },
	} {
		if err := ensure(); !errors.Is(err, ErrLoopbackNumberUnavailable) {
			t.Fatalf("foreign node accepted: %v", err)
		}
	}
	if calls != 3 || len(h.removeCalls) != 0 || len(h.addNodeCalls) != 0 || len(h.shareCalls) != 0 {
		t.Fatal("identity check changed existing nodes")
	}
}
