package containerd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func provisionTestIDs(t *testing.T, c *Client, id, service string) {
	t.Helper()
	c.subIDDir = t.TempDir()
	for file, start := range map[string]string{"subuid": "131072", "subgid": "262144"} {
		if err := os.WriteFile(filepath.Join(c.subIDDir, file), []byte(SnapshotKey(id, service)+":"+start+":65536\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSubordinateRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subuid")
	for _, tc := range []struct {
		entry string
		want  bool
	}{
		{"other:131072:65536", false},
		{"app:0:65536", false},
		{"app:131072:65535", false},
		{"app:4294960000:65536", false},
		{"app:131072:65536\napp:262144:65536", false},
		{"app:131072:65536\nother:65537:65536", false},
		{"app:131072:65536\nother:196607:65536", false},
		{"app:131072:65536\nother:196608:65536\nanother:65536:65536", true},
	} {
		if err := os.WriteFile(path, []byte(tc.entry+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := subordinateRange(path, "app"); (err == nil) != tc.want {
			t.Errorf("%q: err=%v, want accepted=%v", tc.entry, err, tc.want)
		}
	}
}

func TestRootRequiresOwnerAndDedicatedNamespace(t *testing.T) {
	c := &Client{}
	provisionTestIDs(t, c, "app", "svc")
	root := appconfig.Entitlement{Type: appconfig.EntitlementContainerRoot}
	owner := trustedkeys.WithCallerRole(t.Context(), trustedkeys.RoleOwner)
	for _, tc := range []struct {
		name, imageUser, service, isolation string
		ctx                                 context.Context
		extra                               appconfig.Entitlement
	}{
		{"empty USER", "", "svc", "", owner, root},
		{"non-root", "1000:1000", "svc", "", owner, root},
		{"unkeyed", "root", "svc", "", t.Context(), root},
		{"operator", "0:0", "svc", "", trustedkeys.WithCallerRole(t.Context(), trustedkeys.RoleOperator), root},
		{"unallocated service", "0:0", "other", "", owner, root},
		{"unmapped group", "0:65536", "svc", "", owner, root},
		{"shared", "root", "svc", "shared-ipc", owner, root},
		{"admin", "root", "svc", "", owner, appconfig.Entitlement{Type: "admin"}},
		{"host network", "0:0", "svc", "", owner, appconfig.Entitlement{Type: "network", Mode: "host"}},
		{"implicit host network", "root", "svc", "", owner, appconfig.Entitlement{Type: "network"}},
		{"devices", "root", "svc", "", owner, appconfig.Entitlement{Type: "gpu"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &appconfig.AppConfig{AppID: "app", ServiceName: tc.service, Isolation: tc.isolation, Entitlements: []appconfig.Entitlement{root}}
			if tc.extra.Type != root.Type {
				cfg.Entitlements = append(cfg.Entitlements, tc.extra)
			}
			spec := localoci.DefaultSpec("rootfs", nil)
			if err := c.applyImageUser(tc.ctx, spec, nil, tc.imageUser, cfg); err == nil || spec.Process.User.UID == 0 || len(spec.Linux.UIDMappings) != 0 {
				t.Fatalf("unexpected root access: user=%+v, error=%v", spec.Process.User, err)
			}
		})
	}
	cfg := &appconfig.AppConfig{AppID: "app", ServiceName: "svc", Entitlements: []appconfig.Entitlement{root, {Type: "network", Mode: "bridge"}}}
	spec := localoci.DefaultSpec("rootfs", nil)
	if err := c.applyImageUser(owner, spec, nil, "root", cfg); err != nil {
		t.Fatal(err)
	}
	if spec.Process.User.UID != 0 || spec.Linux.UIDMappings[0].HostID != 131072 || spec.Linux.GIDMappings[0].HostID != 262144 ||
		!spec.Process.NoNewPrivileges || len(spec.Process.Capabilities.Bounding) != 0 {
		t.Fatalf("unexpected owner-approved identity: %+v %+v", spec.Process, spec.Linux)
	}
	labels := wendyLabels("app", "svc", "1", nil, cfg.Entitlements, "", nil)
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var saved specs.Spec
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if err := c.validateStoredIdentity(&saved, labels); err == nil {
		t.Fatal("allowed restart without image binding")
	}
	labels[rootImageLabel] = "approved"
	if err := c.validateStoredIdentity(&saved, labels); err != nil {
		t.Fatal(err)
	}
	if err := c.validateStoredIdentity(&saved, nil); err == nil {
		t.Fatal("allowed restart without a saved grant")
	}
	saved.Linux.UIDMappings[0].HostID++
	if err := c.validateStoredIdentity(&saved, labels); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed allocation: %v", err)
	}
	if err := c.applyImageUser(owner, spec, nil, "1000:1000", &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: "build"}}}); err == nil {
		t.Fatal("ordinary app accepted privileged build")
	}
}
