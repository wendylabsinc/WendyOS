package mcp

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestRunInProcessSession(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	s := New(&config.Config{}, nil)
	conn := &grpcclient.AgentConnection{Host: "example", Addr: "example:50052"}
	s.SetConn(conn)
	s.runCommandFn = func(context.Context, []string, commandTarget, int) (string, bool, error) {
		t.Fatal("child process attempted")
		return "", false, nil
	}
	path := runProject(t)
	calls := 0
	s.SetProjectBackend(ProjectBackend{Run: func(ctx context.Context, got *grpcclient.AgentConnection, r deploy.Request) (*deploy.Receipt, error) {
		calls++
		if got != conn || r.ProjectPath != path || !r.Start || !r.WaitReady || r.Service != "api" || r.ReadinessTimeout != time.Second*10 {
			t.Fatalf("request %+v", r)
		}
		io.WriteString(r.Progress, "compiler output")
		return &deploy.Receipt{App: "api", Status: "ready", Readiness: "passed"}, nil
	}})
	args := map[string]any{"project_path": path, "service": "api", "wait_ready": true, "readiness_timeout_seconds": 10, "include_output": true, "max_bytes": 6}
	embedded := context.WithValue(t.Context(), embeddedRunKey{}, true)
	for _, ctx := range []context.Context{t.Context(), embedded} {
		result, err := s.handleRun(ctx, callToolReq("run", args))
		if err != nil || result.IsError {
			t.Fatalf("%v %v", result, err)
		}
		out := structuredMap(t, result)
		if out["status"] != "ready" || out["readiness"] != "passed" || out["output"] != "output" || out["truncated"] != true {
			t.Fatalf("response %+v", out)
		}
	}
	args["device"] = "other"
	result, err := s.handleRun(embedded, callToolReq("run", args))
	if err != nil || !result.IsError || calls != 2 {
		t.Fatalf("override ignored: %v %v", result, err)
	}
}
