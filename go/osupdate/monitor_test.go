package osupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type monitorAgent struct {
	agentpb.WendyAgentServiceClient
	status  func(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error)
	version func(context.Context) (*agentpb.GetAgentVersionResponse, error)
	closed  int
}

func (a *monitorAgent) GetOSUpdateStatus(ctx context.Context, req *agentpb.GetOSUpdateStatusRequest, _ ...grpc.CallOption) (*agentpb.GetOSUpdateStatusResponse, error) {
	return a.status(ctx, req)
}
func (a *monitorAgent) GetAgentVersion(ctx context.Context, _ *agentpb.GetAgentVersionRequest, _ ...grpc.CallOption) (*agentpb.GetAgentVersionResponse, error) {
	return a.version(ctx)
}
func (a *monitorAgent) Close() error { a.closed++; return nil }
func (a *monitorAgent) dial(context.Context) (agentpb.WendyAgentServiceClient, io.Closer, error) {
	return a, a, nil
}

func running(v string) *agentpb.GetAgentVersionResponse {
	return &agentpb.GetAgentVersionResponse{OsVersion: &v}
}

func TestBaselineAndClearanceRequireSeparateEvidence(t *testing.T) {
	client := &monitorAgent{status: func(_ context.Context, req *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
		if !req.GetIncludeEngineStatus() {
			return nil, status.Error(codes.Unavailable, "offline")
		}
		return &agentpb.GetOSUpdateStatusResponse{HasResult: true, CreatedAtUnix: 42, EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "A"}}, nil
	}}
	b, err := ReadBaseline(t.Context(), client, "current")
	if err != nil || b != (Baseline{PreVersion: "current", BootedSlot: "A", ResultAtUnix: 42}) {
		t.Fatalf("baseline %+v, error %v", b, err)
	}
	if ClearsRecord(t.Context(), client) {
		t.Fatal("transport failure was taken as proof of record clearing")
	}
}

func TestMonitorWaitsForNewReceiptAndHonorsRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		client := new(monitorAgent)
		client.version = func(context.Context) (*agentpb.GetAgentVersionResponse, error) { return running("same"), nil }
		client.status = func(_ context.Context, req *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
			if !req.GetIncludeEngineStatus() {
				t.Fatal("missing engine probe")
			}
			if client.closed == 0 {
				return &agentpb.GetOSUpdateStatusResponse{HasResult: true, CreatedAtUnix: start.Unix(), Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED}, nil
			}
			return &agentpb.GetOSUpdateStatusResponse{HasResult: true, CreatedAtUnix: time.Now().Unix(), Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK, Note: "firmware fallback", EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "B", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "A"}, {Slot: "B", Booted: true, RootfsHealth: "normal"}}}}, nil
		}
		b := Baseline{PreVersion: "same", BootedSlot: "A", ResultAtUnix: start.Unix()}
		result, err := (Monitor{Dial: client.dial}).AwaitOutcome(t.Context(), b)
		if err != nil || result.Outcome != RolledBack || result.RollbackReason != NotBooted || client.closed != 2 || time.Since(start) != 2*time.Second {
			t.Fatalf("outcome %+v, closes %d, error %v", result, client.closed, err)
		}
	})
}

func TestMonitorStopsImmediatelyForLegacyStatusRPC(t *testing.T) {
	client := &monitorAgent{
		status: func(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
			return nil, status.Error(codes.Unimplemented, "legacy")
		},
		version: func(context.Context) (*agentpb.GetAgentVersionResponse, error) { return running("new"), nil },
	}
	result, err := (Monitor{Dial: client.dial}).AwaitOutcome(t.Context(), Baseline{PreVersion: "old"})
	if err != nil || client.closed != 1 || result.Outcome != VersionChanged || status.Code(result.StatusErr) != codes.Unimplemented {
		t.Fatalf("result %+v, closes %d, err %v", result, client.closed, err)
	}
}

func TestMonitorStopsOnIdentityRefusal(t *testing.T) {
	denied := errors.New("identity refused")
	for _, stage := range []string{"dial", "status", "version"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client := new(monitorAgent)
				client.status = func(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
					if stage == "status" {
						return nil, fmt.Errorf("probe: %w", denied)
					}
					return &agentpb.GetOSUpdateStatusResponse{HasResult: true, CreatedAtUnix: start.Unix(), Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED}, nil
				}
				client.version = func(context.Context) (*agentpb.GetAgentVersionResponse, error) {
					if stage != "version" {
						t.Fatal("queried a refused target")
					}
					return nil, denied
				}
				m := Monitor{IdentityRefused: denied, Dial: client.dial}
				wantCloses := 1
				if stage == "dial" {
					wantCloses = 0
					m.Dial = func(context.Context) (agentpb.WendyAgentServiceClient, io.Closer, error) { return nil, nil, denied }
				}
				_, err := m.AwaitOutcome(t.Context(), Baseline{})
				if !errors.Is(err, denied) || client.closed != wantCloses || time.Since(start) != 0 {
					t.Fatalf("refusal at %s: closes %d error %v", stage, client.closed, err)
				}
			})
		})
	}
}

func TestMonitorCancellationDoesNotDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := Monitor{Dial: func(context.Context) (agentpb.WendyAgentServiceClient, io.Closer, error) {
		t.Fatal("dialed after cancellation")
		return nil, nil, context.Canceled
	}}
	if err := m.WaitOnline(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := m.RunningVersion(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := m.AwaitOutcome(ctx, Baseline{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMonitorRefreshesVersionAfterTransientFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		client := new(monitorAgent)
		client.version = func(ctx context.Context) (*agentpb.GetAgentVersionResponse, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 10*time.Second {
				t.Fatal("unbounded version probe")
			}
			if client.closed == 0 {
				return nil, status.Error(codes.Unavailable, "restarting")
			}
			return running("new"), nil
		}
		v, err := (Monitor{Dial: client.dial}).RunningVersion(t.Context())
		if err != nil || v.GetOsVersion() != "new" || client.closed != 2 || time.Since(start) != 2*time.Second {
			t.Fatalf("version %v, closes %d, err %v", v, client.closed, err)
		}
	})
}

func TestRetryOSUpdateOutcomeWaitsForBootGate(t *testing.T) {
	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	baseline := Baseline{ResultAtUnix: now.Add(-10 * time.Minute).Unix(), BootedSlot: "B"}
	if !baseline.Assess(&agentpb.GetOSUpdateStatusResponse{HasResult: false}, nil, nil, now).ShouldPoll() {
		t.Fatal("agent-online response without a committed result ended the postboot wait")
	}
	if !baseline.Assess(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Add(-time.Hour).Unix(),
	}, nil, nil, now).ShouldPoll() {
		t.Fatal("stale result ended the postboot wait")
	}
	if !baseline.Assess(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: baseline.ResultAtUnix,
	}, nil, nil, now).ShouldPoll() {
		t.Fatal("previous attempt's fresh committed result ended the postboot wait")
	}
	if !baseline.Assess(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Unix(),
		EngineStatus:  &agentpb.OSUpdateEngineStatus{CurrentSlot: "B"},
	}, nil, nil, now).ShouldPoll() {
		t.Fatal("unchanged booted slot ended the postboot wait")
	}
	if baseline.Assess(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Unix(),
		EngineStatus:  &agentpb.OSUpdateEngineStatus{CurrentSlot: "A"},
	}, nil, nil, now).ShouldPoll() {
		t.Fatal("fresh committed result did not end the postboot wait")
	}
	if baseline.Assess(nil, status.Error(codes.Unimplemented, "old agent"), nil, now).ShouldPoll() {
		t.Fatal("unsupported status RPC must use the version fallback immediately")
	}
}

func TestVerifiedSlotSwitchStopsPolling(t *testing.T) {
	b := Baseline{PreVersion: "same", BootedSlot: "A"}
	resp := &agentpb.GetOSUpdateStatusResponse{EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "B", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "A"}, {Slot: "B", Booted: true, RootfsHealth: "normal"}}}}
	result := b.Assess(resp, nil, running("same"), time.Now())
	if result.Outcome != SlotSwitched || result.ShouldPoll() {
		t.Fatalf("unexpected verdict %+v", result)
	}
}

func TestMonitorWaitsForSuccessfulProbeAcrossRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		client := new(monitorAgent)
		client.version = func(ctx context.Context) (*agentpb.GetAgentVersionResponse, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 3*time.Second {
				t.Fatal("version probe inherited the relay deadline")
			}
			if client.closed == 0 {
				return nil, status.Error(codes.Unavailable, "not ready")
			}
			return running("current"), nil
		}
		m := Monitor{OnlineDialTimeout: 15 * time.Second, Dial: func(ctx context.Context) (agentpb.WendyAgentServiceClient, io.Closer, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 15*time.Second {
				t.Fatal("incorrect relay dial deadline")
			}
			return client, client, nil
		}}
		if err := m.WaitOnline(t.Context()); err != nil || client.closed != 2 || time.Since(start) != 8*time.Second {
			t.Fatalf("closes %d, error %v", client.closed, err)
		}
	})
}
