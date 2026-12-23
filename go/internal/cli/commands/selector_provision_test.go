package commands

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func TestCommandProviderNamePrecedesMesh(t *testing.T) {
	setTempConfig(t, &config.Config{})
	t.Setenv("WENDY_AGENT_SOCKET", "")
	const key = "mesh://00000000-0000-4000-8000-000000000001/00000000-0000-4000-8000-000000000002"
	oldRead, oldDescribe := meshDirectoryRead, describeOperatorMeshTarget
	oldMesh, oldDirect := connectOperatorMeshSelector, connectMCPDirectFn
	t.Cleanup(func() {
		meshDirectoryRead, describeOperatorMeshTarget = oldRead, oldDescribe
		connectOperatorMeshSelector, connectMCPDirectFn = oldMesh, oldDirect
	})
	entry := sessionbroker.OperatorTargetInfo{Name: "local", Platform: "WendyOS", Selector: key, Expires: time.Now().Add(time.Hour).UnixMilli()}
	meshDirectoryRead = func(context.Context) (sessionbroker.OperatorDirectory, error) {
		return sessionbroker.OperatorDirectory{State: "ready", Devices: []sessionbroker.OperatorTargetInfo{entry}}, nil
	}
	describeOperatorMeshTarget = func(context.Context, string) (sessionbroker.OperatorTargetInfo, error) { return entry, nil }
	direct, mesh := &grpcclient.AgentConnection{}, &grpcclient.AgentConnection{}
	dials := 0
	connectOperatorMeshSelector = func(_ context.Context, selector string) (*grpcclient.AgentConnection, error) {
		dials++
		if selector != key {
			t.Fatal(selector)
		}
		return mesh, nil
	}
	connectMCPDirectFn = func(_ context.Context, addr string) (*grpcclient.AgentConnection, error) {
		dials++
		if addr != "local:50051" {
			t.Fatal(addr)
		}
		return direct, nil
	}
	for selector, want := range map[string]*grpcclient.AgentConnection{"local": direct, key: mesh} {
		dials = 0
		if got, err := connectMCPDevice(t.Context(), selector); err != nil || got != want || dials != 1 {
			t.Fatalf("%s got %p, want %p, dials=%d err=%v", selector, got, want, dials, err)
		}
	}
}

func TestSimulatorAdapterProvisioningAvoidsTerminal(t *testing.T) {
	root := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(k, root)
	}
	// The materialized runtime tree is read-only. Restore directory write
	// permissions before TempDir attempts to remove its contents.
	t.Cleanup(func() {
		if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		}); err != nil {
			t.Error(err)
		}
	})
	profile := robotTestProfile(t, robotTestStore(t), "robot")
	conn := robotTestRunningVM(t, "robot", profile)
	conn.ContainerService = &robotRestartClient{}
	robotTestHTTP(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("runtime absent") })
	defer forceBuildProgressInteractive(true)()
	oldProgram := buildProgressProgram
	t.Cleanup(func() { buildProgressProgram = oldProgram })
	buildProgressProgram = func(tea.Model) *tea.Program { t.Fatal("unexpected terminal program"); return nil }
	stop := errors.New("fake build completed")
	robots := managedRobots()
	robots.Deploy = simulatorAdapters(func(ctx context.Context, _ *grpcclient.AgentConnection, p managedvm.Project) error {
		if p.Config == nil || !detachedJSONRun(ctx) {
			t.Fatal("expected detached robot project")
		}
		if err := runBuildWithProgress(ctx, "Building robot fixture", dumpRawAlways, func(_ context.Context, stream, logw io.Writer) error {
			io.WriteString(stream, "#1 [1/1] RUN simulator\n#1 DONE 0.1s\n")
			return nil
		}); err != nil {
			return err
		}
		return stop
	}).Deploy
	var err error
	stdout, stderr := captureBoth(t, func() {
		defer setBuildProgressOut(os.Stdout)()
		err = robots.Reconcile(t.Context(), conn, false)
	})
	if !errors.Is(err, stop) || stdout != "" || !strings.Contains(stderr, "Building robot fixture") {
		t.Fatalf("provisioning err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}
