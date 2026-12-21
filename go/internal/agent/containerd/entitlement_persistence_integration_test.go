//go:build linux

package containerd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// The unit round-trip models containerd's empty-label deletion. This test
// checks the real metadata store through a fresh connection, as restoration
// after an agent restart would see it.
func TestIntegrationEntitlementsSurviveMetadataReload(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	want := []appconfig.Entitlement{
		{Type: appconfig.EntitlementCamera},
		{Type: appconfig.EntitlementEpisodeWrite},
		{Type: appconfig.EntitlementNotifications},
		{Type: appconfig.EntitlementBluetooth},
		{Type: appconfig.EntitlementGPU},
		{Type: appconfig.EntitlementNPU},
		{Type: appconfig.EntitlementSerial, Device: "ttyACM0"},
	}
	labels := wendyLabels("sh.wendy.restore", "", "1", nil, want, "", nil)
	labels["sh.wendy/test-empty"] = ""
	ctr, err := c.client.NewContainer(ctx, "restore-entitlements", containerd.WithNewSpec(), containerd.WithContainerLabels(labels))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctr.Delete(context.WithoutCancel(ctx)) })
	reopened, err := containerd.New(os.Getenv(containerdIntegrationEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reloaded, err := reopened.LoadContainer(ctx, ctr.ID())
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := reloaded.Labels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted["sh.wendy/test-empty"]; exists {
		t.Fatal("fixture did not exercise containerd's empty-label deletion")
	}
	got := parseEntitlementsFromAnnotations(persisted)
	if len(got) != len(want) {
		t.Fatalf("restored %d entitlements, want %d: %+v", len(got), len(want), got)
	}
	for _, entitlement := range want {
		restored, ok := entitlementOfType(got, entitlement.Type)
		if !ok || !reflect.DeepEqual(restored, entitlement) {
			t.Errorf("restored %+v, want %+v", restored, entitlement)
		}
	}
}

// A stopped app keeps its socket directory mount. Restore with a fresh
// connection and manager, without starting the app or redeploying its image.
func TestIntegrationRestoreNamedRecordingSockets(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	const app, service = "studio", "forecast"
	streams := studioRecordingStreams()
	grants := []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite, Streams: streams}}
	labels := wendyLabels(app, service, "1", nil, grants, "", nil)
	option, err := recordingStreamsOption(grants)
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := c.client.NewContainer(ctx, ContainerName(app, service), containerd.WithNewSpec(), containerd.WithContainerLabels(labels), option)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctr.Delete(context.WithoutCancel(ctx)) })

	old := services.AppDataSocketRootPath
	services.AppDataSocketRootPath = shortTempDir(t)
	defer func() { services.AppDataSocketRootPath = old }()
	reopened, err := containerd.New(os.Getenv(containerdIntegrationEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	sockets := services.NewAppDataSocketManager(t.Context(), c.logger, nil)
	defer sockets.ReleaseApp(app)
	next := &Client{client: reopened, namespace: c.namespace, logger: c.logger, dataSocketProvider: sockets}
	next.RestoreAppSystemAPISockets(ctx)
	for name := range streams {
		paths, err := filepath.Glob(filepath.Join(services.AppDataSocketRootPath, "*", appconfig.RecordingServiceDirectory(service), name+".sock"))
		if err != nil || len(paths) != 1 {
			t.Fatalf("missing socket for %s: %v %v", name, paths, err)
		}
		conn, err := net.Dial("unixpacket", paths[0])
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
}
