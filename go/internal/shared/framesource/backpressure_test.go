package framesource_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/wendylabsinc/wendy/go/internal/shared/framesource"
	"github.com/wendylabsinc/wendy/go/internal/shared/framesource/framesourcetest"
)

func TestBackpressureDrainsFramesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := framesourcetest.NewFake("backpressure", 8, 4)
		stream, err := source.Open(t.Context(), framesource.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()

		const capacity = 64
		const frames = capacity + 1
		pushed := make(chan struct{}, frames)
		go func() {
			for id := range frames {
				source.Push(framesourcetest.Frame(uint64(id), 8, 4))
				pushed <- struct{}{}
			}
			source.End(nil)
		}()

		synctest.Wait()
		if got := len(pushed); got != capacity {
			t.Errorf("queued %d frames before reading, want %d", got, capacity)
		}

		for id := range frames {
			frame, err := stream.Next(t.Context())
			if err != nil || frame == nil || frame.GetFrameId() != uint64(id) {
				t.Fatalf("Next() = %v, %v; want frame %d", frame, err, id)
			}
		}
		if frame, err := stream.Next(t.Context()); frame != nil || !errors.Is(err, io.EOF) {
			t.Fatalf("Next() = %v, %v; want EOF after all frames", frame, err)
		}
	})
}

func TestBackpressureCancelUnblocksReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := framesourcetest.NewFake("canceled-reader", 8, 4)
		stream, err := source.Open(t.Context(), framesource.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		result := make(chan error, 1)
		go func() {
			_, err := stream.Next(ctx)
			result <- err
		}()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("Next() returned %v before cancellation", err)
		default:
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("Next() = %v, want context.Canceled", err)
		}
		for range 2 {
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if got := source.Closes(); got != 1 {
			t.Fatalf("source closed %d times, want 1", got)
		}
	})
}
