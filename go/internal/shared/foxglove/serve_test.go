package foxglove

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func (*foxgloveExecTestServer) ListContainers(*agentpb.ListContainersRequest, agentpb.WendyContainerService_ListContainersServer) error {
	return nil
}

func TestServeReleasesResourcesOnFailedDeployment(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr()
	listener.Close()
	opts := Options{LocalPort: addr.(*net.TCPAddr).Port, Distro: "humble", RMW: "rmw_cyclonedds_cpp"}
	agent := &grpcclient.AgentConnection{ContainerService: newFoxgloveExecTestClient(t, func(agentpb.WendyContainerService_ExecContainerServer) error {
		t.Error("relay opened after failed deployment")
		return errors.New("unexpected relay")
	})}
	var releases int
	var project string
	failure := errors.New("deployment failed")
	host := Host{
		Resolve: func(context.Context) (*grpcclient.AgentConnection, func(), error) {
			return agent, func() { releases++ }, nil
		},
		Deploy: func(_ context.Context, conn *grpcclient.AgentConnection, dir string, cfg *appconfig.AppConfig) error {
			if conn != agent || cfg.AppID != AppID {
				t.Fatal("unexpected deployment target")
			}
			if l, err := net.Listen("tcp", addr.String()); err == nil {
				l.Close()
				t.Fatal("port was unreserved during deployment")
			}
			project = dir
			return failure
		},
		Ready: func() { t.Error("announced ready after deployment failure") },
	}
	if err := host.Serve(context.Background(), opts); !errors.Is(err, failure) {
		t.Fatalf("deploy error = %v", err)
	}
	if releases != 1 {
		t.Fatalf("connection released %d times", releases)
	}
	if _, err := os.Stat(project); !os.IsNotExist(err) {
		t.Fatalf("project cleanup = %v", err)
	}
	reopened, err := net.Listen("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}
