// Package localsocket provides Unix-domain listeners for local gRPC servers.
// Callers choose which services a socket exposes and control access through
// caller-specific directory ownership, permissions, and container mounts.
package localsocket

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// Listen creates the socket's parent directory, removes any stale socket at
// path, listens on it, and restricts it to mode 0660.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on unix socket: %w", err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		lis.Close()
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	// Defence in depth: local gRPC sockets rely on filesystem and mount access
	// controls rather than network authentication. Assert the mode is not
	// world-accessible before serving — a stray umask, a filesystem that ignored
	// the chmod, or a future edit that widened it must fail loudly rather than
	// silently expose local APIs to every host UID.
	fi, err := os.Stat(path)
	if err != nil {
		lis.Close()
		return nil, fmt.Errorf("stat socket: %w", err)
	}
	if fi.Mode().Perm()&0o007 != 0 {
		lis.Close()
		return nil, fmt.Errorf("socket %s is world-accessible (mode %#o); refusing to serve", path, fi.Mode().Perm())
	}
	return lis, nil
}

// AdminAppPath is the app-facing link to the host control socket. Only the
// inner directory is mounted into admin containers.
func AdminAppPath(hostPath string) string {
	return filepath.Join(filepath.Dir(hostPath), "apps", filepath.Base(hostPath))
}

// ListenAdmin keeps the host socket and its app-facing link beneath a
// root-only directory. A host user with a matching numeric GID cannot reach
// either path. Entitled apps get a read-only mount of the inner directory
// and a dedicated supplementary group, so they can reconnect after restart.
func ListenAdmin(path string, gid int) (net.Listener, error) {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(parent, 0700); err != nil {
		return nil, err
	}
	app := AdminAppPath(path)
	dir := filepath.Dir(app)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return nil, err
	}
	if err := os.Remove(app); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	lis, err := Listen(path)
	if err != nil {
		return nil, err
	}
	if err := os.Chown(path, -1, gid); err != nil {
		lis.Close()
		return nil, fmt.Errorf("setting admin socket group: %w", err)
	}
	if err := os.Link(path, app); err != nil {
		lis.Close()
		return nil, fmt.Errorf("linking app control socket: %w", err)
	}
	return lis, nil
}
