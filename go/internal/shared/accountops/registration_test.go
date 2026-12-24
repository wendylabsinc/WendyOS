package accountops

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestRegisterDeploymentSkipsOnlyLocalSocket(t *testing.T) {
	var reports int
	accounts := Services{Report: func(string, ...any) { reports++ }}
	conn := &grpcclient.AgentConnection{Host: "unix:/run/wendy.sock"}
	if err := accounts.RegisterDeployment(context.Background(), conn, []string{"app"}); err != nil || reports != 1 {
		t.Fatalf("local registration returned %v with %d reports", err, reports)
	}
	conn.Host = "device.example"
	if err := accounts.RegisterDeployment(context.Background(), conn, []string{"app"}); err == nil {
		t.Fatal("remote deployment bypassed enrollment check")
	}
}
