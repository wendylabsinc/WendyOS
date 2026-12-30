package deploy

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDelivery(t *testing.T) {
	failure := errors.New("failure")
	for _, tc := range []struct {
		name     string
		delivery Delivery
		calls    string
		want     error
	}{
		{"cancelled", Delivery{}, "", context.Canceled},
		{"reuse", Delivery{}, "verify ", nil},
		{"reuse failed", Delivery{}, "verify ", failure},
		{"preflight failed", Delivery{}, "verify prepare ", failure},
		{"cancel preflight", Delivery{}, "verify prepare ", context.Canceled},
		{"release", Delivery{RecordRelease: true}, "prepare chunks ", nil},
		{"create only", Delivery{CreateOnly: true}, "prepare registry ", nil},
		{"unsupported", Delivery{RegistryOnly: true}, "prepare registry ", nil},
		{"disabled", Delivery{DisableChunks: true}, "verify prepare registry ", nil},
		{"acknowledged", Delivery{}, "verify prepare chunks ", failure},
		{"cancel upload", Delivery{}, "verify prepare chunks ", failure},
		{"fallback", Delivery{}, "verify prepare chunks fallback registry ", nil},
		{"decline", Delivery{}, "verify prepare chunks fallback ", failure},
		{"cancel fallback", Delivery{}, "verify prepare chunks fallback ", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "cancelled" {
				cancel()
			}
			var calls string
			d := tc.delivery
			d.Reuse = func(context.Context) (bool, error) {
				calls += "verify "
				if tc.name == "reuse failed" {
					return true, failure
				}
				return tc.name == "reuse", nil
			}
			d.Prepare = func(_ context.Context, chunked bool) error {
				calls += "prepare "
				if chunked == (d.CreateOnly || d.RegistryOnly || d.DisableChunks) {
					t.Fatalf("chunked = %v", chunked)
				}
				if tc.name == "preflight failed" {
					return failure
				}
				if tc.name == "cancel preflight" {
					cancel()
				}
				return nil
			}
			d.Chunks = func(context.Context) (bool, error) {
				calls += "chunks "
				if tc.name == "cancel upload" {
					cancel()
				}
				if tc.name == "release" {
					return true, nil
				}
				return tc.name == "acknowledged", failure
			}
			d.Fallback = func(_ context.Context, cause error, elapsed time.Duration) error {
				calls += "fallback "
				if cause != failure || elapsed < 0 {
					t.Fatalf("fallback %v %v", cause, elapsed)
				}
				if tc.name == "decline" {
					return cause
				}
				if tc.name == "cancel fallback" {
					cancel()
				}
				return nil
			}
			d.Registry = func(context.Context) error { calls += "registry "; return nil }
			if err := d.Deliver(ctx); !errors.Is(err, tc.want) || calls != tc.calls {
				t.Fatalf("got %q, %v, want %q, %v", calls, err, tc.calls, tc.want)
			}
		})
	}
}
