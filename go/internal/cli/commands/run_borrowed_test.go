package commands

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type borrowedRunCloser struct{ calls int }

func (c *borrowedRunCloser) Close() error { c.calls++; return nil }

func TestRunWithAgentReleasesEmbeddedRPCs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prev := runWithAgentRecordedFn
	t.Cleanup(func() { runWithAgentRecordedFn = prev })
	closer := &borrowedRunCloser{}
	conn := &grpcclient.AgentConnection{Host: "unix:agent", ExtraClosers: []io.Closer{closer}}
	parent := t.Context()
	failure := errors.New("deployment failed")
	for _, robot := range []bool{false, true} {
		var operation context.Context
		runWithAgentRecordedFn = func(ctx context.Context, got *grpcclient.AgentConnection, _ string, _ *appconfig.AppConfig, _ runOptions, _ *deployMetrics) error {
			if got != conn || ctx.Err() != nil {
				t.Fatal("expected live caller connection")
			}
			operation = ctx
			if robot {
				return failure
			}
			return nil
		}
		opts := runOptions{skipCloudRegistration: true, managedRobot: robot, detach: true}
		if !robot {
			opts.issueReceipt = func(deploy.Receipt) {}
		}
		err := runWithAgent(parent, conn, t.TempDir(), &appconfig.AppConfig{AppID: "robot"}, opts)
		if (robot && !errors.Is(err, failure)) || (!robot && err != nil) {
			t.Fatal(err)
		}
		if operation == nil || operation.Err() != context.Canceled || parent.Err() != nil || closer.calls != 0 {
			t.Fatal("expected only deployment RPCs to be cancelled")
		}
	}
	conn.Close()
	if closer.calls != 1 {
		t.Fatalf("caller close count %d", closer.calls)
	}
}
