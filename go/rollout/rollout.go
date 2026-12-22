// Package rollout applies a caller-supplied single-device operation in order.
// Discovery, connections and presentation remain with the caller.
package rollout

import "context"

// Result retains the target and original error for each attempted operation.
// Missing results indicate unattempted targets, never success.
type Result[T any] struct {
	Target T
	Err    error
}

// Run executes apply serially. A canceled context stops scheduling new work
// even when keepGoing is true. Each failure remains inspectable in results.
// A non-nil return error indicates cancellation before all targets ran.
func Run[T any](ctx context.Context, targets []T, keepGoing bool, apply func(context.Context, T) error) ([]Result[T], error) {
	out := make([]Result[T], 0, len(targets))
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		err := apply(ctx, t)
		out = append(out, Result[T]{t, err})
		if err != nil && !keepGoing {
			break
		}
	}
	return out, nil
}
