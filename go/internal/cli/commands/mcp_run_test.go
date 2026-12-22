package commands

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestRunMCPProjectUsesBorrowedAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := mcpProjectFixture(t, map[string]string{"wendy.json": `{"appId":"robot"}`, "Dockerfile": "FROM scratch\n"})
	conn := &grpcclient.AgentConnection{Host: "unix:agent"}
	orig := runWithAgentRecordedFn
	t.Cleanup(func() { runWithAgentRecordedFn = orig })
	var progress bytes.Buffer
	runWithAgentRecordedFn = func(ctx context.Context, got *grpcclient.AgentConnection, dir string, cfg *appconfig.AppConfig, opts runOptions, _ *deployMetrics) error {
		if got != conn || dir != root || !opts.detach || opts.deploy || opts.isWatch() || !opts.yes || cfg.AppID != "robot" {
			t.Fatal("incorrect target or run options")
		}
		if runProgressWriter(ctx) != &progress {
			t.Fatal("no progress writer")
		}
		return opts.reportDetachedRun(ctx, got, cfg.AppID)
	}
	req := deploy.Request{ProjectPath: root, Start: true, Progress: &progress}
	receipt, err := runMCPProject(t.Context(), conn, req)
	if err != nil || receipt == nil || receipt.App != "robot" || receipt.Status != "started" || receipt.Readiness != "not_checked" {
		t.Fatalf("result %+v err %v", receipt, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runMCPProject(ctx, conn, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
