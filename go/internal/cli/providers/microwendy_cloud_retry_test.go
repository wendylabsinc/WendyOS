package providers

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLiteCloudSetupRecoversAndBoundsRetries(t *testing.T) {
	for _, recover := range []bool{false, true} {
		t.Run(fmt.Sprint(recover), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				start := time.Now()
				failure := fmt.Errorf("read Lite session grant acknowledgement: %w", io.ErrClosedPipe)
				err := connectLiteCloudWithRetry(context.Background(), func(renew bool) error {
					attempts++
					if renew {
						t.Fatal("transport failure refreshed the operator certificate")
					}
					if recover && attempts == 3 {
						return nil
					}
					return failure
				}, []time.Duration{2 * time.Second, 5 * time.Second})
				if attempts != 3 || time.Since(start) != 7*time.Second {
					t.Fatalf("attempts=%d elapsed=%v", attempts, time.Since(start))
				}
				if recover {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, failure) || !strings.Contains(err.Error(), "after 3 attempts") {
					t.Fatalf("lost final failure or attempt count: %v", err)
				}
			})
		})
	}
}

func TestLiteCloudSetupRetryClassification(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"EOF", io.EOF, true},
		{"partial acknowledgement", io.ErrUnexpectedEOF, true},
		{"closed pipe", io.ErrClosedPipe, true},
		{"closed connection", net.ErrClosed, true},
		{"reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"broken pipe", syscall.EPIPE, true},
		{"timeout", os.ErrDeadlineExceeded, true},
		{"unavailable", status.Error(codes.Unavailable, "board reconnecting"), true},
		{"broker unavailable", &clouddefaults.TunnelClosedError{Reason: status.Error(codes.Unavailable, "board reconnecting")}, true},
		{"broker timeout", status.Error(codes.DeadlineExceeded, "session setup timed out"), true},
		{"permission denied", status.Error(codes.PermissionDenied, "missing tunnel:connect"), false},
		{"unauthenticated", status.Error(codes.Unauthenticated, "sign in again"), false},
		{"broker denied", &clouddefaults.TunnelClosedError{Reason: status.Error(codes.PermissionDenied, "denied")}, false},
		{"certificate", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, false},
		{"device identity", errors.New("device identity does not match"), false},
		{"invalid acknowledgement", errors.New("device returned invalid Lite session grant acknowledgement"), false},
		{"protocol", errors.New("unsupported device protocol version 1.0"), false},
		{"cancelled", context.Canceled, false},
		{"broker cancelled", status.Error(codes.Canceled, "cancelled"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			failure := fmt.Errorf("session setup: %w", tc.err)
			err := connectLiteCloudWithRetry(context.Background(), func(bool) error {
				attempts++
				return failure
			}, []time.Duration{0, 0})
			want := 1
			if tc.retry {
				want = 3
			}
			if attempts != want || !errors.Is(err, failure) {
				t.Fatalf("attempts=%d want=%d err=%v", attempts, want, err)
			}
		})
	}
}

func TestLiteCloudSetupCancellationInterruptsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		done := make(chan error, 1)
		go func() {
			done <- connectLiteCloudWithRetry(ctx, func(bool) error {
				attempts++
				return io.ErrClosedPipe
			}, []time.Duration{time.Hour})
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("attempts=%d err=%v", attempts, err)
		}
	})
}

func TestLiteCloudSetupDoesNotRetryExpiredCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err := connectLiteCloudWithRetry(ctx, func(bool) error {
		attempts++
		cancel()
		return io.ErrClosedPipe
	}, []time.Duration{0, 0})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	if err := connectLiteCloudWithRetry(ctx, func(bool) error {
		t.Fatal("dialled with cancelled context")
		return nil
	}, []time.Duration{0, 0}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLiteCloudSetupRenewsOnlyOnceAcrossTransportRetries(t *testing.T) {
	var renews []bool
	err := connectLiteCloudWithRetry(context.Background(), func(renew bool) error {
		renews = append(renews, renew)
		if len(renews) == 2 {
			return io.ErrClosedPipe
		}
		return status.Error(codes.PermissionDenied, "invalid Lite principal request")
	}, []time.Duration{0, 0})
	if !slices.Equal(renews, []bool{false, true, false}) || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("renews=%v err=%v", renews, err)
	}
}
