package dbusproxy

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

func TestIsAvailable(t *testing.T) {
	// Just verify it doesn't panic. The result depends on the host.
	_ = IsAvailable()
}

func TestSocketDir(t *testing.T) {
	dir := SocketDir("my-app")
	expected := "/run/wendy/dbus-proxy/my-app"
	if dir != expected {
		t.Errorf("SocketDir() = %q, want %q", dir, expected)
	}
}

func TestNewManager(t *testing.T) {
	m := NewManager(nil)
	if m == nil {
		t.Fatal("NewManager returned nil")
	}
	if m.processes == nil {
		t.Fatal("processes map not initialized")
	}
}

func TestStopNonExistent(t *testing.T) {
	m := NewManager(nil)
	err := m.Stop("does-not-exist")
	if err != nil {
		t.Errorf("Stop non-existent should return nil, got %v", err)
	}
}

func TestStopAll_Empty(t *testing.T) {
	m := NewManager(nil)
	// Should not panic with no processes.
	m.StopAll()
}

func TestStopAllPreservesSocketDirectoryForRunningContainerMount(t *testing.T) {
	socketDir := filepath.Join(t.TempDir(), "mounted-proxy")
	if err := os.Mkdir(socketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(zap.NewNop())
	m.processes["app"] = &proxyProcess{socketDir: socketDir}

	m.StopAll()

	if _, err := os.Stat(socketDir); err != nil {
		t.Fatalf("StopAll removed bind-mounted socket directory: %v", err)
	}
	if len(m.processes) != 0 {
		t.Fatalf("StopAll left %d tracked processes, want 0", len(m.processes))
	}
}

func TestStopRemovesSocketDirectoryAtContainerLifecycleEnd(t *testing.T) {
	socketDir := filepath.Join(t.TempDir(), "stopped-proxy")
	if err := os.Mkdir(socketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(zap.NewNop())
	m.processes["app"] = &proxyProcess{socketDir: socketDir}

	if err := m.Stop("app"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socketDir); !os.IsNotExist(err) {
		t.Fatalf("Stop kept socket directory, stat error = %v", err)
	}
}

func TestSocketDirContainsAppID(t *testing.T) {
	tests := []struct {
		appID string
		want  string
	}{
		{"simple", filepath.Join(baseDir, "simple")},
		{"my-bt-app", filepath.Join(baseDir, "my-bt-app")},
		{"app_with_underscores", filepath.Join(baseDir, "app_with_underscores")},
	}

	for _, tt := range tests {
		t.Run(tt.appID, func(t *testing.T) {
			got := SocketDir(tt.appID)
			if got != tt.want {
				t.Errorf("SocketDir(%q) = %q, want %q", tt.appID, got, tt.want)
			}
		})
	}
}

func TestStartFailsWithoutProxy(t *testing.T) {
	if IsAvailable() {
		t.Skip("xdg-dbus-proxy is available, skipping negative test")
	}

	// Verify that Start returns an error when xdg-dbus-proxy isn't installed.
	// We need to ensure the socket dir doesn't leak.
	m := NewManager(nil)
	_, err := m.Start(t.Context(), "test-fail", uint32(os.Getuid()))
	if err == nil {
		t.Error("Start should fail when xdg-dbus-proxy is not available")
		// Clean up just in case.
		_ = m.Stop("test-fail")
	}

	// Socket dir should not exist after failure.
	socketDir := SocketDir("test-fail")
	if _, statErr := os.Stat(socketDir); statErr == nil {
		t.Errorf("socket dir %q should not exist after failed start", socketDir)
		os.RemoveAll(socketDir)
	}
}

// dbus-daemon only accepts a UID that resolves to an account. Hosts resolve
// systemd's volatile records, so the default app UID needs no OS change.
func TestDefaultAppUserGetsAVolatileAccount(t *testing.T) {
	previousDir, previousConf := userDBDir, nsswitchPath
	t.Cleanup(func() { userDBDir, nsswitchPath = previousDir, previousConf })
	userDBDir = filepath.Join(t.TempDir(), "userdb")
	nsswitchPath = filepath.Join(t.TempDir(), "nsswitch.conf")
	const uid = 65532
	if _, err := user.LookupId("65532"); err == nil {
		t.Skip("this host already has an account for the default app UID")
	}

	if err := os.WriteFile(nsswitchPath, []byte("passwd: files\ngroup: files systemd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckClientUID(uid); err == nil {
		t.Fatal("accepted a UID that this host cannot resolve")
	}
	if err := os.WriteFile(nsswitchPath, []byte("# passwd: files\npasswd:\t compat systemd # local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckClientUID(uid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(userDBDir); !os.IsNotExist(err) {
		t.Fatalf("a check changed the host: %v", err)
	}
	if err := CheckClientUID(2134567890); err == nil {
		t.Fatal("accepted another UID without an account")
	}
	if err := ensureClientAccount(uid); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"65532.user", "wendy-app.user", "65532.group", "wendy-app.group"} {
		data, err := os.ReadFile(filepath.Join(userDBDir, name))
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]any
		if err := json.Unmarshal(data, &record); err != nil || record["gid"] != float64(uid) {
			t.Errorf("%s = %s (%v)", name, data, err)
		}
	}
	if err := ensureClientAccount(uid); err != nil {
		t.Fatalf("second app: %v", err)
	}
}
