package liteconnect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
)

func TestConnectSerialWithRetrySucceedsAfterTransientFailures(t *testing.T) {
	origFn, origDelay := connectSerialFn, serialConnectRetryDelay
	defer func() { connectSerialFn, serialConnectRetryDelay = origFn, origDelay }()
	serialConnectRetryDelay = time.Millisecond

	var attempts int
	connectSerialFn = func(_ context.Context, _ *liteclient.WendyLiteClient, _ string) error {
		attempts++
		if attempts < serialConnectMaxAttempts {
			return errors.New("reading header: read timeout")
		}
		return nil
	}

	connector := New()
	var retries int
	connector.Retry = func(port string, err error, next, limit int) {
		retries++
		if port != "/dev/cu.usbmodem2101" || err == nil || next != attempts+1 || limit != serialConnectMaxAttempts {
			t.Errorf("unexpected retry %q: %v (attempt %d of %d)", port, err, next, limit)
		}
	}
	if err := connector.connectSerialWithRetry(t.Context(), nil, "/dev/cu.usbmodem2101"); err != nil {
		t.Fatalf("connectSerialWithRetry() error = %v, want nil after eventual success", err)
	}
	if retries != attempts-1 || New().Retry != nil {
		t.Errorf("want caller-specific retry reporting for each failure, got %d retries", retries)
	}
	if attempts != serialConnectMaxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, serialConnectMaxAttempts)
	}
}

func TestSerialReservationTimeoutIsReportedOnce(t *testing.T) {
	previous := connectSerialFn
	t.Cleanup(func() { connectSerialFn = previous })
	attempts := 0
	connectSerialFn = func(context.Context, *liteclient.WendyLiteClient, string) error {
		attempts++
		return errors.Join(liteclient.ErrSerialPortUnavailable, serialsession.ErrBusy)
	}
	if err := New().connectSerialWithRetry(t.Context(), nil, "test"); !errors.Is(err, serialsession.ErrBusy) || attempts != 1 {
		t.Fatalf("busy board: error %v after %d attempts", err, attempts)
	}
}

func TestReplacedBoardIsNotRetriedOnAClosedClient(t *testing.T) {
	previous := connectSerialFn
	t.Cleanup(func() { connectSerialFn = previous })
	attempts := 0
	connectSerialFn = func(context.Context, *liteclient.WendyLiteClient, string) error {
		attempts++
		return fmt.Errorf("%w: %w while connecting", liteclient.ErrSerialPortUnavailable, liteclient.ErrSelectedBoardChanged)
	}
	if err := New().connectSerialWithRetry(t.Context(), nil, "test"); !errors.Is(err, liteclient.ErrSelectedBoardChanged) || attempts != 1 {
		t.Fatalf("replaced board: error %v after %d attempts", err, attempts)
	}
}

func TestConnectSerialWithRetryGivesUpAfterMaxAttempts(t *testing.T) {
	origFn, origDelay := connectSerialFn, serialConnectRetryDelay
	defer func() { connectSerialFn, serialConnectRetryDelay = origFn, origDelay }()
	serialConnectRetryDelay = time.Millisecond

	wantErr := errors.New("reading header: read timeout")
	var attempts int
	connectSerialFn = func(_ context.Context, _ *liteclient.WendyLiteClient, _ string) error {
		attempts++
		return wantErr
	}

	err := New().connectSerialWithRetry(context.Background(), nil, "/dev/cu.usbmodem2101")
	if !errors.Is(err, wantErr) {
		t.Fatalf("connectSerialWithRetry() error = %v, want it to wrap %v", err, wantErr)
	}
	if attempts != serialConnectMaxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, serialConnectMaxAttempts)
	}
	if !strings.Contains(err.Error(), "/dev/cu.usbmodem2101") {
		t.Errorf("error %q should mention the serial port", err.Error())
	}
}

func TestSerialRetryStopsOnCancellation(t *testing.T) {
	previous, previousDelay := connectSerialFn, serialConnectRetryDelay
	t.Cleanup(func() { connectSerialFn, serialConnectRetryDelay = previous, previousDelay })
	serialConnectRetryDelay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	connectSerialFn = func(gotCtx context.Context, _ *liteclient.WendyLiteClient, _ string) error {
		if gotCtx != ctx {
			t.Fatal("serial connection did not receive the caller context")
		}
		attempts++
		cancel()
		return errors.New("temporary serial failure")
	}
	if err := New().connectSerialWithRetry(ctx, nil, "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry error = %v", err)
	}
	if attempts != 1 {
		t.Fatalf("made %d attempts after cancellation", attempts)
	}
}
