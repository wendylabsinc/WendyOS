package containerd

import (
	"context"
	"errors"

	"encoding/json"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildCNIConfig(t *testing.T) {
	tmp := t.TempDir()
	orig := cniSubnetRegistryPath
	cniSubnetRegistryPath = tmp + "/subnets.json"
	t.Cleanup(func() { cniSubnetRegistryPath = orig })
	subnet, err := allocateSubnet("com.example.myapp")
	if err != nil {
		t.Fatalf("allocateSubnet: %v", err)
	}
	cfg := buildBridgeCNIConfig("com.example.myapp", subnet, false, false)
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if m["type"] != "bridge" {
		t.Errorf("type = %q, want bridge", m["type"])
	}
	// Bridge name must fit within the 15-char kernel limit (IFNAMSIZ-1).
	bridge, _ := m["bridge"].(string)
	if len(bridge) > 15 {
		t.Errorf("bridge name %q is %d chars, must be ≤15 (IFNAMSIZ-1)", bridge, len(bridge))
	}
	if !strings.HasPrefix(bridge, "wendy-") {
		t.Errorf("bridge name %q should start with wendy-", bridge)
	}
	ipam, ok := m["ipam"].(map[string]interface{})
	if !ok {
		t.Fatal("ipam field missing or wrong type")
	}
	if ipam["type"] != "host-local" {
		t.Errorf("ipam.type = %q, want host-local", ipam["type"])
	}
	if ipam["subnet"] != subnet {
		t.Errorf("ipam.subnet = %q, want %q", ipam["subnet"], subnet)
	}
}

func TestBuildBridgeCNICheckConfigCarriesPreviousResult(t *testing.T) {
	result := `{"cniVersion":"0.4.0","ips":[{"version":"4","address":"10.1.2.3/28","gateway":"10.1.2.1"}]}`
	cfgJSON, err := buildBridgeCNICheckConfig("com.example.myapp", "10.1.2.0/28", result, false, false)
	if err != nil {
		t.Fatalf("build check config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	prev, ok := cfg["prevResult"].(map[string]any)
	if !ok || prev["cniVersion"] != "0.4.0" {
		t.Fatalf("prevResult not preserved: %#v", cfg["prevResult"])
	}
	if _, err := buildBridgeCNICheckConfig("com.example.myapp", "10.1.2.0/28", `{broken`, false, false); err == nil {
		t.Fatal("malformed previous result was accepted")
	}
}

func TestBridgeName(t *testing.T) {
	// Short appID: direct embedding.
	if got := bridgeName("myapp"); got != "wendy-br-myapp" {
		t.Errorf("bridgeName(%q) = %q, want wendy-br-myapp", "myapp", got)
	}
	// Long appID: hash fallback, must be ≤15 chars.
	long := bridgeName("com.example.myapp")
	if len(long) > 15 {
		t.Errorf("bridgeName(long) = %q (%d chars), must be ≤15", long, len(long))
	}
	if !strings.HasPrefix(long, "wendy-") {
		t.Errorf("bridgeName(long) = %q, should start with wendy-", long)
	}
	// Deterministic: same appID → same name.
	if bridgeName("com.example.myapp") != bridgeName("com.example.myapp") {
		t.Error("bridgeName should be deterministic")
	}
}

func TestAllocateSubnet(t *testing.T) {
	// Redirect the registry to a temp dir so tests don't pollute/share real state.
	tmp := t.TempDir()
	orig := cniSubnetRegistryPath
	cniSubnetRegistryPath = tmp + "/subnets.json"
	t.Cleanup(func() { cniSubnetRegistryPath = orig })

	s1, err := allocateSubnet("com.example.app1")
	if err != nil {
		t.Fatalf("allocateSubnet app1: %v", err)
	}
	s2, err := allocateSubnet("com.example.app2")
	if err != nil {
		// app2 might collide with app1 in the test registry; that's OK to test.
		t.Logf("allocateSubnet app2 returned error (possible collision): %v", err)
		return
	}
	if s1 == s2 {
		t.Errorf("different appIDs should get different subnets, both got %q", s1)
	}
	// Subnets are /28 blocks within 10.0.0.0/8.
	for _, s := range []string{s1, s2} {
		if !strings.HasPrefix(s, "10.") {
			t.Errorf("subnet %q should start with 10.", s)
		}
		if !strings.HasSuffix(s, "/28") {
			t.Errorf("subnet %q should be a /28", s)
		}
	}
	// Deterministic: same appID → same subnet (returns from registry).
	s1Again, err := allocateSubnet("com.example.app1")
	if err != nil {
		t.Fatalf("allocateSubnet app1 (second call): %v", err)
	}
	if s1Again != s1 {
		t.Error("allocateSubnet should be deterministic")
	}
}

func TestValidateCNIInputs(t *testing.T) {
	validNetns := "/proc/1234/ns/net"
	validFD := "/proc/self/fd/5"

	if err := validateCNIInputs("com.example.app", "com.example.app@svc", validNetns); err != nil {
		t.Errorf("valid inputs rejected: %v", err)
	}
	if err := validateCNIInputs("com.example.app", "com.example.app@svc", validFD); err != nil {
		t.Errorf("fd-style netnsPath rejected: %v", err)
	}
	validBind := "/run/wendy/netns/com.example.app@svc"
	if err := validateCNIInputs("com.example.app", "com.example.app@svc", validBind); err != nil {
		t.Errorf("bind-mount netnsPath rejected: %v", err)
	}
	if err := validateCNIInputs("..", "container", validNetns); err == nil {
		t.Error("pure-dot appID should be rejected")
	}
	if err := validateCNIInputs("valid", "", validNetns); err == nil {
		t.Error("empty containerID should be rejected")
	}
	if err := validateCNIInputs("valid", "bad\x00id", validNetns); err == nil {
		t.Error("containerID with NUL should be rejected")
	}
	if err := validateCNIInputs("valid", "bad\nid", validNetns); err == nil {
		t.Error("containerID with LF should be rejected")
	}
	if err := validateCNIInputs("valid", "ctr", "/etc/passwd"); err == nil {
		t.Error("arbitrary netnsPath should be rejected")
	}
	if err := validateCNIInputs("valid", "ctr", "/proc/abc/ns/net"); err == nil {
		t.Error("non-numeric PID in netnsPath should be rejected")
	}
}

func TestWriteHostsFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/hosts"
	entries := map[string]string{
		"db":  "10.89.1.2",
		"api": "10.89.1.3",
	}
	if err := writeHostsFile(path, entries); err != nil {
		t.Fatalf("writeHostsFile error: %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading hosts file: %v", err)
	}
	s := string(content)
	if !strings.Contains(s, "10.89.1.2\tdb") {
		t.Errorf("hosts file missing db entry, got:\n%s", s)
	}
	if !strings.Contains(s, "10.89.1.3\tapi") {
		t.Errorf("hosts file missing api entry, got:\n%s", s)
	}
	if !strings.Contains(s, "127.0.0.1\tlocalhost") {
		t.Errorf("hosts file missing localhost entry, got:\n%s", s)
	}
}

// The hosts file is a container's /etc/hosts: a process that has given up root
// inside the container must still be able to read it.
func TestWriteHostsFileIsWorldReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	if err := writeHostsFile(path, map[string]string{"api": "10.89.1.3"}); err != nil {
		t.Fatalf("writeHostsFile error: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat hosts file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("hosts file mode = %o, want 644", got)
	}
}

// withTempServiceHostsDir points serviceHostsDir at a directory that does not
// exist yet, as after a boot, and returns it.
func withTempServiceHostsDir(t *testing.T) string {
	t.Helper()
	orig := serviceHostsDir
	serviceHostsDir = filepath.Join(t.TempDir(), "hosts")
	t.Cleanup(func() { serviceHostsDir = orig })
	return serviceHostsDir
}

// TestMountServiceHosts covers which containers get the app's hosts file as
// /etc/hosts at create. The CLI sends each service its own config with a
// service name and no services map, for Compose and wendy.json apps alike, so
// the mount must not depend on that map (WDY-4452).
func TestMountServiceHosts(t *testing.T) {
	tests := []struct {
		name string
		cfg  appconfig.AppConfig
		want bool
	}{
		{
			name: "service of an isolated app, as the CLI sends it",
			cfg:  appconfig.AppConfig{AppID: "shop", ServiceName: "worker", Isolation: "isolated"},
			want: true,
		},
		{
			name: "service of an isolated app with the services map",
			cfg: appconfig.AppConfig{AppID: "shop", ServiceName: "worker", Isolation: "isolated",
				Services: map[string]*appconfig.ServiceConfig{"api": {}, "worker": {}}},
			want: true,
		},
		{
			name: "isolated app without a service name",
			cfg:  appconfig.AppConfig{AppID: "shop", Isolation: "isolated"},
			want: false,
		},
		{
			name: "service of an app without isolation",
			cfg:  appconfig.AppConfig{AppID: "shop", ServiceName: "worker"},
			want: false,
		},
		{
			name: "service of a shared-network app",
			cfg:  appconfig.AppConfig{AppID: "shop", ServiceName: "worker", Isolation: "shared-network"},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := withTempServiceHostsDir(t)
			// This agent started api, so it has its address when worker is created.
			c := &Client{
				serviceIPs:       map[string]map[string]string{"shop": {"api": "10.143.211.146"}},
				serviceIPsLoaded: map[string]bool{"shop": true},
			}
			spec := localoci.DefaultSpec("rootfs", []string{"sleep", "infinity"})

			if err := c.mountServiceHosts(context.Background(), spec, &tt.cfg, tt.cfg.AppID, tt.cfg.ServiceName); err != nil {
				t.Fatalf("mountServiceHosts: %v", err)
			}

			var sources []string
			for _, m := range spec.Mounts {
				if m.Destination == "/etc/hosts" {
					sources = append(sources, m.Source)
				}
			}
			hostsPath := filepath.Join(dir, "shop")
			if !tt.want {
				if len(sources) != 0 {
					t.Errorf("/etc/hosts mounted from %v, want the image's own file", sources)
				}
				if _, err := os.Stat(hostsPath); !os.IsNotExist(err) {
					t.Errorf("hosts file written for a container that does not mount it; stat err = %v", err)
				}
				return
			}
			if len(sources) != 1 || sources[0] != hostsPath {
				t.Fatalf("/etc/hosts mounted from %v, want exactly %s", sources, hostsPath)
			}
			content, err := os.ReadFile(hostsPath)
			if err != nil {
				t.Fatalf("reading the mounted hosts file: %v", err)
			}
			if got, want := string(content), "127.0.0.1\tlocalhost\n10.143.211.146\tapi\n"; got != want {
				t.Errorf("hosts file = %q, want %q", got, want)
			}
		})
	}
}

// TestServiceHostsMountSource: only the mount mountServiceHosts adds is taken
// for the agent's hosts file.
func TestServiceHostsMountSource(t *testing.T) {
	base := "/run/wendy/hosts"
	tests := []struct {
		name   string
		mounts []specs.Mount
		want   string
	}{
		{name: "no mounts"},
		{
			name:   "hosts file of an app",
			mounts: []specs.Mount{{Destination: "/etc/resolv.conf", Source: "/run/wendy/mesh/shop/resolv.conf"}, {Destination: "/etc/hosts", Source: base + "/shop"}},
			want:   base + "/shop",
		},
		{name: "hosts file from elsewhere", mounts: []specs.Mount{{Destination: "/etc/hosts", Source: "/etc/hosts"}}},
		{name: "another file from the hosts directory", mounts: []specs.Mount{{Destination: "/etc/resolv.conf", Source: base + "/shop"}}},
		{name: "below the hosts directory", mounts: []specs.Mount{{Destination: "/etc/hosts", Source: base + "/shop/hosts"}}},
		{name: "directory with the same prefix", mounts: []specs.Mount{{Destination: "/etc/hosts", Source: base + "-evil/shop"}}},
		{name: "path that leaves the hosts directory", mounts: []specs.Mount{{Destination: "/etc/hosts", Source: base + "/../shop"}}},
		{name: "the hosts directory itself", mounts: []specs.Mount{{Destination: "/etc/hosts", Source: base}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := serviceHostsMountSource(tt.mounts, base)
			if got != tt.want || ok != (tt.want != "") {
				t.Errorf("serviceHostsMountSource = %q, %v; want %q", got, ok, tt.want)
			}
		})
	}
}

// TestRecreateServiceHostsForStart: a reboot empties /run but containerd keeps
// the container and its /etc/hosts mount, and the runtime will not create a
// task whose mount source is missing. The file must be back before the start.
func TestRecreateServiceHostsForStart(t *testing.T) {
	// An agent that started api itself: it holds the app's addresses.
	newClient := func() *Client {
		return &Client{
			logger:           zap.NewNop(),
			serviceIPs:       map[string]map[string]string{"shop": {"api": "10.143.211.146"}},
			serviceIPsLoaded: map[string]bool{"shop": true},
		}
	}
	ctx := context.Background()

	t.Run("recreates a file lost to a reboot", func(t *testing.T) {
		dir := withTempServiceHostsDir(t)
		hostsPath := filepath.Join(dir, "shop")
		newClient().recreateServiceHostsForStart(ctx, []specs.Mount{{Destination: "/etc/hosts", Source: hostsPath, Type: "bind"}})

		content, err := os.ReadFile(hostsPath)
		if err != nil {
			t.Fatalf("hosts file was not recreated: %v", err)
		}
		// api was started earlier in this boot, so its address is known.
		if got, want := string(content), "127.0.0.1\tlocalhost\n10.143.211.146\tapi\n"; got != want {
			t.Errorf("hosts file = %q, want %q", got, want)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat hosts directory: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("hosts directory mode = %o, want 700", got)
		}
	})

	t.Run("brings a file that is still there up to date without replacing it", func(t *testing.T) {
		dir := withTempServiceHostsDir(t)
		hostsPath := filepath.Join(dir, "shop")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Running siblings have this file mounted. It still lists db, which
		// has since stopped.
		if err := writeHostsFile(hostsPath, map[string]string{"api": "10.143.211.146", "db": "10.143.211.147"}); err != nil {
			t.Fatalf("writeHostsFile: %v", err)
		}
		before, err := os.Stat(hostsPath)
		if err != nil {
			t.Fatal(err)
		}
		newClient().recreateServiceHostsForStart(ctx, []specs.Mount{{Destination: "/etc/hosts", Source: hostsPath, Type: "bind"}})

		content, err := os.ReadFile(hostsPath)
		if err != nil {
			t.Fatalf("reading hosts file: %v", err)
		}
		if got, want := string(content), "127.0.0.1\tlocalhost\n10.143.211.146\tapi\n"; got != want {
			t.Errorf("hosts file = %q, want %q", got, want)
		}
		if after, err := os.Stat(hostsPath); err != nil || !os.SameFile(before, after) {
			t.Errorf("the hosts file was replaced (stat err = %v); the running siblings keep reading the old one", err)
		}
	})

	t.Run("leaves a container without the mount alone", func(t *testing.T) {
		dir := withTempServiceHostsDir(t)
		newClient().recreateServiceHostsForStart(ctx, []specs.Mount{
			{Destination: "/etc/hosts", Source: "/etc/hosts", Type: "bind"},
			{Destination: "/etc/resolv.conf", Source: filepath.Join(dir, "shop"), Type: "bind"},
		})
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("hosts directory created for a container that does not mount a hosts file; stat err = %v", err)
		}
	})
}

// TestCNIExecPATHIncludesSystemDirs guards against a real bug: the bridge
// exec's PATH was restricted to CNIBinDir only (to prevent third-party binary
// hijacking), which is correct for resolving "bridge"/"host-local" but broke
// the vendored bridge plugin's own real "iptables" shell-out (NAT/masquerade
// setup) with "executable file not found in $PATH" — every CNI ADD failed.
// CNIBinDir must stay first (delegation resolution takes priority); the
// system dirs must still be present for iptables to be found.
func TestCNIExecPATHIncludesSystemDirs(t *testing.T) {
	path := CNIBinDir + cniSystemPathDirs
	dirs := strings.Split(path, ":")
	if dirs[0] != CNIBinDir {
		t.Fatalf("PATH must start with CNIBinDir for delegation resolution, got %q", path)
	}
	for _, want := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		found := false
		for _, d := range dirs {
			if d == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("PATH %q missing %q (needed to locate iptables)", path, want)
		}
	}
}

func TestBridgeCheckRequiresDefaultRouteProof(t *testing.T) {
	for _, tc := range []struct {
		name, routes      string
		internet, wantErr bool
	}{
		{"bridge missing", `[]`, true, true},
		{"bridge wrong gateway", `[{"dst":"0.0.0.0/0","gw":"10.1.2.2"}]`, true, true},
		{"bridge verified", `[{"dst":"0.0.0.0/0","gw":"10.1.2.1"}]`, true, false},
		{"mesh scoped", `[]`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := `{"cniVersion":"0.4.0","routes":` + tc.routes + `}`
			_, err := buildBridgeCNICheckConfig("com.example.myapp", "10.1.2.0/28", result, tc.internet, false)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CHECK route proof error=%v", err)
			}
		})
	}
}

func TestCheckedCNIDelReportsRealCanceledExecution(t *testing.T) {
	withTempSubnetRegistry(t)
	c := &Client{logger: zap.NewNop()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Exercise the actual pinned self-exec command's Run failure, without
	// launching a second test binary as though it were a CNI multiplexer.
	err := c.cniDelChecked(ctx, "com.example.checked", "com.example.checked", "/proc/123/ns/net")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("checked canceled DEL = %v", err)
	}
	if err := c.CNIDel(ctx, "com.example.checked", "com.example.checked", "/proc/123/ns/net"); err != nil {
		t.Fatalf("existing best-effort DEL changed behavior: %v", err)
	}
}

func TestCheckedCNIDelReportsInvalidOwnershipAndSubnetState(t *testing.T) {
	withTempSubnetRegistry(t)
	c := &Client{logger: zap.NewNop()}
	if err := c.cniDelChecked(context.Background(), "../other-app", "app", "/proc/123/ns/net"); err == nil {
		t.Fatal("checked DEL accepted invalid app ownership")
	}
	if err := os.WriteFile(cniSubnetRegistryPath, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.cniDelChecked(context.Background(), "com.example.checked", "com.example.checked", "/proc/123/ns/net"); err == nil {
		t.Fatal("checked DEL ignored corrupt subnet state")
	}
}
