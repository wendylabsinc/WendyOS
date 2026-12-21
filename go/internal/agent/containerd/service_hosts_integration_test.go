//go:build linux

package containerd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// WDY-4452: a service of an isolated app is created with the app's hosts file
// mounted at /etc/hosts, so it resolves its siblings by service name. The CLI
// sends each service its own config, with a service name and no services map.
// Every other container keeps its image's /etc/hosts. Needs a disposable
// containerd, like the other integration tests.
func TestIntegrationIsolatedServiceMountsHostsFile(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	createReplaceTestImage(t, c, ctx)
	dir := withTempServiceHostsDir(t)

	for _, tc := range []struct {
		name string
		cfg  appconfig.AppConfig
		want []string
	}{
		{
			name: "service of an isolated app",
			cfg:  appconfig.AppConfig{AppID: "hosts-isolated", ServiceName: "worker", Version: "1", Isolation: "isolated"},
			want: []string{filepath.Join(dir, "hosts-isolated")},
		},
		{
			name: "isolated app without a service name",
			cfg:  appconfig.AppConfig{AppID: "hosts-single", Version: "1", Isolation: "isolated"},
		},
		{
			name: "service of an app without isolation",
			cfg:  appconfig.AppConfig{AppID: "hosts-plain", ServiceName: "worker", Version: "1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := ContainerName(tc.cfg.AppID, tc.cfg.ServiceName)
			req := &agentpb.CreateContainerRequest{AppName: name, ImageName: replaceTestImage}
			if err := c.CreateContainerWithProgress(ctx, req, &tc.cfg, nil); err != nil {
				t.Fatalf("CreateContainerWithProgress: %v", err)
			}
			ctr, err := c.client.LoadContainer(ctx, name)
			if err != nil {
				t.Fatalf("loading container: %v", err)
			}
			spec, err := ctr.Spec(ctx)
			if err != nil {
				t.Fatalf("reading container spec: %v", err)
			}
			var got []string
			for _, m := range spec.Mounts {
				if m.Destination == "/etc/hosts" {
					got = append(got, m.Source)
				}
			}
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("/etc/hosts mounted from %v, want %v", got, tc.want)
			}
			// A later start must find the mount it has to keep alive across a reboot.
			if source, ok := serviceHostsMountSource(spec.Mounts, dir); ok != (len(tc.want) == 1) {
				t.Fatalf("serviceHostsMountSource = %q, %v", source, ok)
			}
		})
	}
}

// A redeploy replaces a service's container while its siblings run. The
// service leaves the app's hosts file as its old container goes, and the file
// the siblings have mounted is written to, not replaced.
func TestIntegrationRedeployTakesTheServiceOutOfTheHostsFile(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	createReplaceTestImage(t, c, ctx)
	hostsPath := filepath.Join(withTempServiceHostsDir(t), "hosts-redeploy")
	cfg := &appconfig.AppConfig{AppID: "hosts-redeploy", ServiceName: "worker", Version: "1", Isolation: "isolated"}
	req := &agentpb.CreateContainerRequest{AppName: "hosts-redeploy_worker", ImageName: replaceTestImage}
	if err := c.CreateContainerWithProgress(ctx, req, cfg, nil); err != nil {
		t.Fatalf("CreateContainerWithProgress: %v", err)
	}
	before, err := os.Stat(hostsPath)
	if err != nil {
		t.Fatalf("the create left no hosts file: %v", err)
	}

	// As after their starts: this agent has given both services an address.
	c.mu.Lock()
	c.recordServiceIP("hosts-redeploy", "api", "10.143.211.146")
	c.recordServiceIP("hosts-redeploy", "worker", "10.143.211.147")
	err = c.publishServiceHostsLocked(ctx, "hosts-redeploy", hostsPath, false)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("publishServiceHostsLocked: %v", err)
	}

	cfg.Version = "2"
	if err := c.CreateContainerWithProgress(ctx, req, cfg, nil); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	data, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "127.0.0.1\tlocalhost\n10.143.211.146\tapi\n"; got != want {
		t.Errorf("hosts file after the redeploy = %q, want %q", got, want)
	}
	if after, err := os.Stat(hostsPath); err != nil || !os.SameFile(before, after) {
		t.Errorf("the hosts file was replaced (stat err = %v); the running sibling keeps reading the old one", err)
	}
}
