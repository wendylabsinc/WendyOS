package dialfailure_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/dialfailure"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type refusal struct{ error }

func (refusal) RefusedIdentityTarget() string { return "fallback.local" }
func (e refusal) Unwrap() error               { return e.error }

func TestPinRecoveryRequiresRefusal(t *testing.T) {
	mismatch := &devicepin.PinMismatchError{Key: "saved-target"}
	if got := dialfailure.PinRecovery(mismatch); got != "" {
		t.Fatalf("unqualified mismatch offered recovery for %q", got)
	}
	wrapped := fmt.Errorf("dial: %w", refusal{mismatch})
	if got := dialfailure.PinRecovery(wrapped); got != "saved-target" {
		t.Fatalf("target = %q", got)
	}
	if got := dialfailure.Describe(wrapped); got.Code != failure.IdentityMismatch {
		t.Fatalf("classification = %+v", got)
	}
}

func TestExplicitFailureWins(t *testing.T) {
	statusErr := fmt.Errorf("cloud: %w", status.Error(codes.Unauthenticated, "test"))
	if !dialfailure.UnauthenticatedCloud(statusErr) {
		t.Fatal("wrapped rejection was lost")
	}
	combined := errors.Join(statusErr, failure.Wrap(errors.New("account changed"), failure.AccountMismatch, failure.ChooseAccount))
	if got := dialfailure.Describe(combined); got.Remedy != failure.ChooseAccount {
		t.Fatalf("classification = %+v", got)
	}
}
