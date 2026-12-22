package commands

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestRunMCPProjectRequiresLiveAuthenticatedTarget(t *testing.T) {
	run := MCPServices().Project.Run
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := deploy.Request{ProjectPath: t.TempDir(), Start: true}
	if _, err := run(ctx, nil, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := run(t.Context(), &grpcclient.AgentConnection{Host: "example.invalid", NoSavedIdentity: true}, req); err == nil {
		t.Fatal("accepted unauthenticated target")
	}
	if _, err := run(t.Context(), &grpcclient.AgentConnection{Host: "unix:agent"}, req); err == nil {
		t.Fatal("accepted target without services")
	}
}
