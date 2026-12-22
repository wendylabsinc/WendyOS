// Package dbusproxy manages xdg-dbus-proxy processes to provide filtered
// D-Bus access for containers. Each container gets its own proxy socket
// that only allows communication with specified D-Bus services (e.g. org.bluez).
package dbusproxy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
)

const (
	baseDir         = "/run/wendy/dbus-proxy"
	hostBusSocket   = "/var/run/dbus/system_bus_socket"
	socketFileName  = "system_bus_socket"
	startupTimeout  = 5 * time.Second
	startupPollWait = 50 * time.Millisecond
)

// proxyProcess tracks a running xdg-dbus-proxy instance.
type proxyProcess struct {
	cmd       *exec.Cmd
	done      chan struct{}
	socketDir string
}

type Manager struct {
	logger    *zap.Logger
	mu        sync.Mutex
	processes map[string]*proxyProcess // keyed by appID
}

func NewManager(logger *zap.Logger) *Manager {
	return &Manager{
		logger:    logger,
		processes: make(map[string]*proxyProcess),
	}
}

// IsAvailable returns true if xdg-dbus-proxy is installed on the system.
func IsAvailable() bool {
	_, err := exec.LookPath("xdg-dbus-proxy")
	return err == nil
}

func SocketDir(appID string) string {
	return filepath.Join(baseDir, appID)
}

// CheckClientUID refuses a UID that the host's dbus-daemon would reject: it
// only accepts clients whose UID resolves to an account. Only the fixed default
// app UID can be given one; never create accounts from an image's passwd.
func CheckClientUID(uid uint32) error {
	if accountExists(uid) || (uid == defaultAppUID && hostReadsUserDB()) {
		return nil
	}
	return fmt.Errorf("D-Bus needs a device account for app UID %d; choose a non-root USER already present on the device (for example 65534:65534 on Debian)", uid)
}

// ConfigureClient runs the filtered proxy with the UID the client presents
// during D-Bus EXTERNAL authentication. The proxy supplies its own credentials
// upstream. Only the proxy directory is shared, read-only, with the container.
// No supplementary host groups or image-supplied environment are inherited.
func ConfigureClient(cmd *exec.Cmd, dir string, uid, gid uint32) error {
	if err := CheckClientUID(uid); err != nil {
		return err
	}
	if err := ensureClientAccount(uid); err != nil {
		return err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("opening proxy directory: %w", err)
	}
	defer f.Close()
	if err := f.Chown(int(uid), -1); err != nil {
		return fmt.Errorf("setting proxy directory owner: %w", err)
	}
	if err := f.Chmod(0o700); err != nil {
		return fmt.Errorf("restricting proxy directory: %w", err)
	}
	if int(uid) != os.Geteuid() {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uid, Gid: gid}
	}
	return nil
}

// Start launches an xdg-dbus-proxy process for the given appID. It creates a
// filtered proxy socket at /run/wendy/dbus-proxy/<appID>/system_bus_socket
// that only allows communication with org.bluez.
// Returns the socket directory path to be mounted into the container.
func (m *Manager) Start(ctx context.Context, appID string, clientUID uint32) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Replace any existing proxy without removing its socket directory. A
	// running container may already have that directory bind-mounted; keeping
	// the inode stable lets the replacement socket become visible there.
	if existing, ok := m.processes[appID]; ok {
		m.stopLocked(appID, existing, false)
	}

	socketDir := SocketDir(appID)
	socketPath := filepath.Join(socketDir, socketFileName)
	socketDirExisted := false
	if _, err := os.Stat(socketDir); err == nil {
		socketDirExisted = true
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspecting proxy socket directory: %w", err)
	}

	// Create the socket directory.
	if err := os.MkdirAll(socketDir, 0755); err != nil {
		return "", fmt.Errorf("creating proxy socket directory: %w", err)
	}
	cleanupFailedStart := func() {
		if socketDirExisted {
			_ = os.Remove(socketPath)
		} else {
			_ = os.RemoveAll(socketDir)
		}
	}

	// An endpoint left by a previous proxy must not satisfy the ready check.
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("removing stale Bluetooth socket: %w", err)
	}

	// Launch xdg-dbus-proxy with a filter that only allows org.bluez.
	// Use exec.Command (not CommandContext) so the proxy outlives the
	// request context that started it. Pdeathsig ensures the proxy is
	// cleaned up if the agent process crashes.
	cmd := exec.Command(
		"xdg-dbus-proxy",
		"unix:path="+hostBusSocket,
		socketPath,
		"--filter",
		"--talk=org.bluez",
	)
	setPdeathsig(cmd)
	if err := ConfigureClient(cmd, socketDir, clientUID, 65532); err != nil {
		cleanupFailedStart()
		return "", err
	}

	if err := cmd.Start(); err != nil {
		cleanupFailedStart()
		return "", fmt.Errorf("starting xdg-dbus-proxy: %w", err)
	}

	// Poll for the socket file to appear.
	deadline := time.Now().Add(startupTimeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socketPath); err == nil {
			break
		}
		time.Sleep(startupPollWait)
	}

	// Final check.
	if _, err := os.Stat(socketPath); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cleanupFailedStart()
		return "", fmt.Errorf("xdg-dbus-proxy socket did not appear within %s", startupTimeout)
	}

	proc := &proxyProcess{
		cmd:       cmd,
		done:      make(chan struct{}),
		socketDir: socketDir,
	}
	m.processes[appID] = proc

	// Monitor the process in background.
	go func() {
		err := cmd.Wait()
		close(proc.done)
		m.mu.Lock()
		defer m.mu.Unlock()
		// Only log if this process is still the active one for this appID.
		if current, ok := m.processes[appID]; ok && current == proc {
			if err != nil {
				m.logger.Warn("xdg-dbus-proxy exited unexpectedly",
					zap.String("app_id", appID),
					zap.Error(err),
				)
			}
			delete(m.processes, appID)
		}
	}()

	m.logger.Info("Started D-Bus proxy",
		zap.String("app_id", appID),
		zap.String("socket_dir", socketDir),
	)

	return socketDir, nil
}

// Stop terminates the proxy process for the given appID and cleans up its socket directory.
func (m *Manager) Stop(appID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	proc, ok := m.processes[appID]
	if !ok {
		return nil
	}

	m.stopLocked(appID, proc, true)
	return nil
}

// StopAll terminates all running proxy processes while preserving their socket
// directories. Client.Close calls this during an agent-only restart while
// containerd tasks remain running; removing a bind-mounted directory would
// replace its inode and make the new agent's socket invisible to those tasks.
func (m *Manager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for appID, proc := range m.processes {
		m.stopLocked(appID, proc, false)
	}
}

// stopLocked kills the proxy process and optionally removes its socket
// directory. The directory must be preserved across agent-only restarts and
// in-place proxy replacement so existing container bind mounts keep observing
// the same directory inode.
// Must be called with m.mu held.
func (m *Manager) stopLocked(appID string, proc *proxyProcess, removeSocketDir bool) {
	if proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Kill()
		<-proc.done
	}
	if removeSocketDir {
		_ = os.RemoveAll(proc.socketDir)
	}
	delete(m.processes, appID)

	m.logger.Info("Stopped D-Bus proxy", zap.String("app_id", appID))
}
