package commands

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestShouldReapplyBinary(t *testing.T) {
	tests := []struct {
		name           string
		binaryProvided bool
		outcome        osUpdateOutcome
		want           bool
	}{
		{
			name:           "--binary + OS applied + back online → re-apply",
			binaryProvided: true,
			outcome:        osUpdateOutcome{applied: true, online: true},
			want:           true,
		},
		{
			name:           "auto-download path is never re-applied",
			binaryProvided: false,
			outcome:        osUpdateOutcome{applied: true, online: true},
			want:           false,
		},
		{
			name:           "no OS update applied → nothing to survive",
			binaryProvided: true,
			outcome:        osUpdateOutcome{applied: false},
			want:           false,
		},
		{
			name:           "applied but device not confirmed online (cloud) → skip inline re-apply",
			binaryProvided: true,
			outcome:        osUpdateOutcome{applied: true, online: false},
			want:           false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldReapplyBinary(tc.binaryProvided, tc.outcome); got != tc.want {
				t.Fatalf("shouldReapplyBinary(%v, %+v) = %v, want %v", tc.binaryProvided, tc.outcome, got, tc.want)
			}
		})
	}
}

// fakeVersionAgentClient scripts GetAgentVersion responses per call via the
// embedded-nil trick (see lifecycleFakeAgentClient in service_lifecycle_test.go).
type fakeVersionAgentClient struct {
	agentpb.WendyAgentServiceClient
	calls   int
	respond func(call int) (*agentpb.GetAgentVersionResponse, error)
}

func (c *fakeVersionAgentClient) GetAgentVersion(_ context.Context, _ *agentpb.GetAgentVersionRequest, _ ...grpc.CallOption) (*agentpb.GetAgentVersionResponse, error) {
	c.calls++
	return c.respond(c.calls)
}

func TestVerifyAgentAfterUpdate(t *testing.T) {
	okResp := &agentpb.GetAgentVersionResponse{Version: "2026.07.01-223311", BinarySha256: "aabb"}
	fastOpts := agentupgrade.VerifyOptions{Timeout: 2 * time.Second, PollInterval: 10 * time.Millisecond}

	t.Run("returns the reported version and hash proof on first-try success", func(t *testing.T) {
		client := &fakeVersionAgentClient{respond: func(int) (*agentpb.GetAgentVersionResponse, error) {
			return okResp, nil
		}}
		res, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "2026.07.01-223311", fastOpts)
		if err != nil {
			t.Fatalf("verifyAgentAfterUpdate() error = %v", err)
		}
		if res.Version != "2026.07.01-223311" {
			t.Fatalf("version = %q, want %q", res.Version, "2026.07.01-223311")
		}
		if !res.HashVerified {
			t.Fatal("HashVerified = false, want true (hashes were compared and matched)")
		}
		if client.calls != 1 {
			t.Fatalf("calls = %d, want 1", client.calls)
		}
	})

	t.Run("a hash-less agent passes the version fallback without claiming hash proof", func(t *testing.T) {
		client := &fakeVersionAgentClient{respond: func(int) (*agentpb.GetAgentVersionResponse, error) {
			return &agentpb.GetAgentVersionResponse{Version: "2026.07.01-223311"}, nil
		}}
		res, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "2026.07.01-223311", fastOpts)
		if err != nil {
			t.Fatalf("verifyAgentAfterUpdate() error = %v", err)
		}
		if res.HashVerified {
			t.Fatal("HashVerified = true, want false (the agent reported no hash — nothing was proven)")
		}
	})

	t.Run("retries a transient RPC error", func(t *testing.T) {
		client := &fakeVersionAgentClient{respond: func(call int) (*agentpb.GetAgentVersionResponse, error) {
			if call == 1 {
				return nil, status.Error(codes.Unavailable, "still starting")
			}
			return okResp, nil
		}}
		res, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "", fastOpts)
		if err != nil {
			t.Fatalf("verifyAgentAfterUpdate() error = %v", err)
		}
		if res.Version != "2026.07.01-223311" {
			t.Fatalf("version = %q, want %q", res.Version, "2026.07.01-223311")
		}
		if client.calls != 2 {
			t.Fatalf("calls = %d, want 2", client.calls)
		}
	})

	t.Run("gives up after the window on persistent RPC errors", func(t *testing.T) {
		client := &fakeVersionAgentClient{respond: func(int) (*agentpb.GetAgentVersionResponse, error) {
			return nil, status.Error(codes.Unavailable, "never came up")
		}}
		_, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "",
			agentupgrade.VerifyOptions{Timeout: 100 * time.Millisecond, PollInterval: 20 * time.Millisecond})
		if err == nil {
			t.Fatal("verifyAgentAfterUpdate() succeeded, want error")
		}
		if !strings.Contains(err.Error(), "could not verify") {
			t.Fatalf("error %q should explain verification failed", err)
		}
	})

	t.Run("a hash mismatch is re-polled until the new agent answers", func(t *testing.T) {
		// The first reconnect can land on the still-alive OLD agent (it only
		// exits ~500ms after committing, longer on darwin), whose cached hash
		// is the old binary's — an early mismatch must not be terminal.
		client := &fakeVersionAgentClient{respond: func(call int) (*agentpb.GetAgentVersionResponse, error) {
			if call < 3 {
				return &agentpb.GetAgentVersionResponse{Version: "2026.06.30-120000", BinarySha256: "oldhash"}, nil
			}
			return okResp, nil
		}}
		res, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "", fastOpts)
		if err != nil {
			t.Fatalf("verifyAgentAfterUpdate() error = %v", err)
		}
		if !res.HashVerified {
			t.Fatal("HashVerified = false, want true once the new agent answered")
		}
		if client.calls != 3 {
			t.Fatalf("calls = %d, want 3", client.calls)
		}
	})

	t.Run("a persistent hash mismatch fails with the verdict after the window", func(t *testing.T) {
		client := &fakeVersionAgentClient{respond: func(int) (*agentpb.GetAgentVersionResponse, error) {
			return &agentpb.GetAgentVersionResponse{Version: "2026.07.01-223311", BinarySha256: "not-what-we-sent"}, nil
		}}
		_, err := verifyAgentAfterUpdate(context.Background(), client, "aabb", "",
			agentupgrade.VerifyOptions{Timeout: 100 * time.Millisecond, PollInterval: 20 * time.Millisecond})
		if err == nil {
			t.Fatal("verifyAgentAfterUpdate() succeeded, want hash-mismatch error")
		}
		if !strings.Contains(err.Error(), "not running the binary") {
			t.Fatalf("error %q should carry the hash-mismatch verdict, not an RPC failure", err)
		}
		if client.calls < 2 {
			t.Fatalf("calls = %d, want >= 2 (mismatch must be re-polled within the window)", client.calls)
		}
	})
}
