//go:build linux

package containerd

import (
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
