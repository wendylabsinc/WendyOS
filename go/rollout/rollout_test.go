package rollout_test

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/rollout"
)

func TestPartial(t *testing.T) {
	offline := errors.New("offline")
	for _, keep := range []bool{false, true} {
		targets := []int{0, 1, 2}
		out, err := rollout.Run(t.Context(), targets, keep, func(ctx context.Context, v int) error {
			if v == 1 {
				return offline
			}
			return nil
		})
		expected := 2
		if keep {
			expected = 3
		}
		if err != nil || len(out) != expected || !errors.Is(out[1].Err, offline) {
			t.Fatalf("%v %v", out, err)
		}
		for i, r := range out {
			if r.Target != i || i != 1 && r.Err != nil {
				t.Fatalf("%v", out)
			}
		}
	}
}
func TestStopOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out, err := rollout.Run(ctx, []int{1, 2}, true, func(ctx context.Context, v int) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || len(out) != 1 {
		t.Fatalf("%v %v", out, err)
	}
}
