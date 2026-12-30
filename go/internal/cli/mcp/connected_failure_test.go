package mcp

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type classifiedRunFailure struct{ class, message string }

func (e classifiedRunFailure) Error() string         { return e.message }
func (e classifiedRunFailure) RunErrorClass() string { return e.class }

func TestConnectedRunDiagnostic(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	project := runProject(t)
	for _, tc := range []struct {
		name     string
		err      error
		progress string
		limit    int
		code     errorCode
		refusal  bool
	}{
		{"disk", classifiedRunFailure{"disk_full", "not enough free disk space"}, "", 5, errCodeInternal, true},
		{"entitlement", classifiedRunFailure{"project_target_mismatch", "the device's agent does not support this entitlement"}, "inspecting", 128, errCodeInternal, true},
		{"authentication", classifiedRunFailure{"device_auth_required", "permission denied"}, "validating", 3, errCodeAuthRequired, false},
		{"ambiguous", config.ErrMultipleSessions, "", 6, errCodeMultipleSessions, false},
		{"misleading log", errors.New("start failed"), "wendy auth login\n" + `{"error":{"code":"disk_full","message":"not enough free disk space"}}`, 256, errCodeInternal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(&config.Config{}, nil)
			s.SetConn(&grpcclient.AgentConnection{Host: "example", Addr: "example:50052"})
			var notified string
			ctx := withRunProgress(t.Context(), newRunProgress(func(_ float64, message string) { notified = message }))
			s.SetProjectBackend(ProjectBackend{Run: func(ctx context.Context, conn *grpcclient.AgentConnection, r deploy.Request) (*deploy.Receipt, error) {
				if tc.progress != "" {
					io.WriteString(r.Progress, tc.progress+"\n")
				}
				return nil, tc.err
			}})
			result, err := s.handleRun(ctx, callToolReq("run", map[string]any{"project_path": project, "max_bytes": tc.limit}))
			if err != nil || !result.IsError {
				t.Fatalf("%v %v", result, err)
			}
			out := structuredMap(t, result)
			output := out["output"].(string)
			expected := tc.err.Error()
			if len(expected) > tc.limit {
				expected = expected[len(expected)-tc.limit:]
			}
			if out["error_code"] != string(tc.code) || strings.Contains(out["message"].(string), "Nothing was deployed") != tc.refusal || len(output) > tc.limit || !strings.HasSuffix(output, strings.TrimSpace(expected)) {
				t.Fatalf("%+v", out)
			}
			if log, ok := s.runLogs[out["build_log_uri"].(string)]; !ok || strings.TrimSpace(log.Output) != output || log.Truncated != out["truncated"] {
				t.Fatalf("log %+v", log)
			}
			if tc.progress != "" && notified == "" {
				t.Fatal("no progress notification")
			}
		})
	}
}

type runCloseCounter struct{ atomic.Int32 }

func (c *runCloseCounter) Close() error { c.Add(1); return nil }

func TestConnectedRunLease(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	s := New(&config.Config{}, nil)
	req := callToolReq("run", map[string]any{"project_path": runProject(t)})
	conn := &grpcclient.AgentConnection{Host: "example", Addr: "example:50052"}
	replacement := &grpcclient.AgentConnection{Host: conn.Host, Addr: conn.Addr}
	s.SetConn(conn)
	s.SetProjectBackend(ProjectBackend{
		WaitReadyUnsupported: func(string, string) error { s.SetConn(replacement); return nil },
		Run: func(context.Context, *grpcclient.AgentConnection, deploy.Request) (*deploy.Receipt, error) {
			t.Fatal("substituted a reconnected session")
			return nil, nil
		},
	})
	result, err := s.handleRun(t.Context(), req)
	if err != nil || !result.IsError || structuredMap(t, result)["error_code"] != string(errCodeNotConnected) {
		t.Fatalf("%v %v", result, err)
	}
	closed := &runCloseCounter{}
	replacement.AddCloser(closed)
	started, finish := make(chan struct{}, 2), make(chan struct{})
	s.SetProjectBackend(ProjectBackend{Run: func(ctx context.Context, got *grpcclient.AgentConnection, r deploy.Request) (*deploy.Receipt, error) {
		if got != replacement {
			t.Error("wrong connection")
		}
		started <- struct{}{}
		select {
		case <-finish:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &deploy.Receipt{Status: "ready", Readiness: "passed"}, nil
	}})
	done := make(chan bool, 2)
	for range 2 {
		go func() { res, err := s.handleRun(t.Context(), req); done <- err == nil && !res.IsError }()
		select {
		case <-started:
		case <-done:
			t.Fatal("deployment did not start")
		}
	}
	next := &grpcclient.AgentConnection{Host: "other", Addr: "other:50052"}
	s.SetConn(next)
	for i := range 2 {
		if closed.Load() != 0 {
			t.Fatalf("closed before borrower %d returned", i)
		}
		finish <- struct{}{}
		if !<-done {
			t.Fatal("start failed")
		}
	}
	if closed.Load() != 1 || s.GetConn() != next {
		t.Fatal("retired session not released exactly once")
	}
}
