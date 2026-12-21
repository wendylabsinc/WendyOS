package dbusproxy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"go.uber.org/zap"
)

// Use only in an isolated Linux test environment with no running system bus.
// A test peer owns two names so the real filter and authentication run without
// a Bluetooth controller.
func TestRealBluetoothProxyNonRoot(t *testing.T) {
	if os.Getenv("WENDY_DBUS_INTEGRATION") != "1" {
		t.Skip("requires isolated Linux runtime")
	}
	if _, err := os.Lstat(hostBusSocket); !os.IsNotExist(err) {
		t.Fatal("expected an isolated runtime without a system bus")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(hostBusSocket), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(t.TempDir(), "bus.conf")
	policy := `<busconfig>
  <type>system</type>
  <listen>unix:path=` + hostBusSocket + `</listen>
  <policy context="default">
    <allow user="root"/>
    <allow user="nobody"/>
    <allow user="daemon"/>
    <allow send_destination="*"/>
    <allow receive_sender="*"/>
  </policy>
  <policy user="root"><allow own="org.bluez"/><allow own="org.example.Unrelated"/></policy>
</busconfig>`
	if err := os.WriteFile(conf, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	bus := exec.CommandContext(ctx, "dbus-daemon", "--config-file="+conf, "--nofork", "--nopidfile")
	bus.Stderr = os.Stderr
	if err := bus.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bus.Process.Kill(); _ = bus.Wait() }()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(hostBusSocket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn, err := dbus.Connect("unix:path="+hostBusSocket, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, name := range []string{"org.bluez", "org.example.Unrelated"} {
		if _, err := conn.RequestName(name, dbus.NameFlagDoNotQueue); err != nil {
			t.Fatal(err)
		}
	}
	m := NewManager(zap.NewNop())
	defer m.Stop("test-client")
	for _, uid := range []uint32{65534, 1} {
		dir, err := m.Start(ctx, "test-client", uid)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "dbus-send", "--bus=unix:path="+filepath.Join(dir, socketFileName), "--print-reply", "--dest=org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus.ListNames")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "org.bluez") || strings.Contains(string(out), "org.example.Unrelated") {
			t.Fatalf("filtered names for UID %d: %s (%v)", uid, out, err)
		}
	}
}
