package serialsession

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The root-owned Agent rendezvous inherits tty read/write admission.
const systemDir = "/run/wendy-lite-usb"

// Bind without listening: the address is solely a kernel lifetime lock, never
// an IPC endpoint. It is shared by all users before the Agent publishes a
// filesystem socket and remains owned while the board's tty re-enumerates.
func tryHostReservation(b Board) (*os.File, bool, error) {
	name := "@wendy-lite-usb-gate-" + b.gateName()
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, false, err
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: name}); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.EADDRINUSE) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return os.NewFile(uintptr(fd), name), true, nil
}

func systemDirectory(port, name string) (string, bool, error) {
	lock := filepath.Join(systemDir, name+".lock")
	d, err := os.Lstat(systemDir)
	if os.IsNotExist(err) && os.Geteuid() == 0 {
		err = os.Mkdir(systemDir, 0755)
		if err != nil && !os.IsExist(err) {
			return "", false, nil
		}
		d, err = os.Lstat(systemDir)
	}
	if os.IsNotExist(err) {
		return systemDir, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !d.IsDir() || d.Sys().(*syscall.Stat_t).Uid != 0 || d.Mode().Perm()&0022 != 0 {
		return "", false, fmt.Errorf("unsafe USB broker directory %s", systemDir)
	}
	if os.Geteuid() == 0 {
		info, err := os.Stat(port)
		if err != nil || info.Mode()&os.ModeCharDevice == 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
			return "", false, nil
		}
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return "", false, err
		}
		f.Close()
		if err := shareEndpoint(port, lock); err != nil {
			return "", false, err
		}
	} else if _, err = os.Lstat(lock); os.IsNotExist(err) {
		return systemDir, false, nil
	} else if err != nil {
		return "", false, err
	}
	return systemDir, true, nil
}
func rw(bits uint32) uint32 {
	if bits&6 == 6 {
		return 6
	}
	return 0
}

type ttyAccess struct {
	stat unix.Stat_t
	acl  []byte
}

func readTTYAccess(port string) (ttyAccess, error) {
	var a ttyAccess
	if err := unix.Stat(port, &a.stat); err != nil {
		return a, err
	}
	var err error
	a.acl, err = deviceACL(port)
	return a, err
}

func (a ttyAccess) sameNode(b ttyAccess) bool {
	return a.stat.Dev == b.stat.Dev && a.stat.Ino == b.stat.Ino
}

func (a ttyAccess) equal(b ttyAccess) bool {
	return a.sameNode(b) && a.stat.Mode == b.stat.Mode && a.stat.Uid == b.stat.Uid && a.stat.Gid == b.stat.Gid && bytes.Equal(a.acl, b.acl)
}

func shareEndpoint(port, path string) error {
	a, err := readTTYAccess(port)
	if err != nil {
		return err
	}
	return a.publish(path)
}

func (a ttyAccess) publish(path string) error {
	if err := os.Chown(path, 0, int(a.stat.Gid)); err != nil {
		return err
	}
	// Only root-owned ttys have a system broker. Mask any existing named
	// grants if the tty has since been transferred to another owner.
	if a.stat.Uid != 0 {
		return os.Chmod(path, 0600)
	}
	// POSIX ACL entries store a little-endian tag, permissions and ID.
	acl := bytes.Clone(a.acl)
	if acl == nil {
		if err := unix.Removexattr(path, "system.posix_acl_access"); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP) {
			return err
		}
		return os.Chmod(path, os.FileMode(0600|rw(a.stat.Mode>>3)<<3|rw(a.stat.Mode)))
	}
	n := len(acl)
	if n < 4 || (n-4)%8 != 0 || binary.LittleEndian.Uint32(acl) != 2 {
		return fmt.Errorf("invalid serial device access ACL")
	}
	for i := 4; i < n; i += 8 {
		p := acl[i+2:]
		binary.LittleEndian.PutUint16(p, uint16(rw(uint32(binary.LittleEndian.Uint16(p)))))
	}
	return unix.Setxattr(path, "system.posix_acl_access", acl, 0)
}

func deviceACL(path string) ([]byte, error) {
	const attr = "system.posix_acl_access"
	n, err := unix.Getxattr(path, attr, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data := make([]byte, n)
	n, err = unix.Getxattr(path, attr, data)
	if err != nil {
		return nil, err
	}
	return data[:n], nil
}

// Read only USB tty metadata. Enumerating generic legacy UARTs can open
// unrelated serial devices as a side effect.
func usbPorts() ([]usbPort, error) {
	var ports []usbPort
	for _, pattern := range []string{"/sys/class/tty/ttyACM*", "/sys/class/tty/ttyUSB*"} {
		entries, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			iface, err := filepath.EvalSymlinks(filepath.Join(entry, "device"))
			if err != nil {
				continue
			}
			for dir := iface; strings.HasPrefix(dir, "/sys/devices/"); dir = filepath.Dir(dir) {
				vendor, err := os.ReadFile(filepath.Join(dir, "idVendor"))
				if err != nil {
					continue
				}
				serial, err := os.ReadFile(filepath.Join(dir, "serial"))
				if err == nil {
					ports = append(ports, usbPort{Name: "/dev/" + filepath.Base(entry), VID: strings.TrimSpace(string(vendor)), SerialNumber: strings.TrimSpace(string(serial))})
				}
				break
			}
		}
	}
	return ports, nil
}

// WatchParkedBoard keeps the existing shared gate accessible to authorized
// callers while the Agent is parked. Reading tty metadata cannot reset a
// board, and a permission change alone never wakes its physical probe.
func (l *Lease) WatchParkedBoard() (func() bool, error) {
	changed, err := l.ProbeChange()
	if err != nil || l.sharedGate == nil || os.Geteuid() != 0 {
		return changed, err
	}
	port, gate := l.Board.Port, l.sharedGate.Name()
	access, err := readTTYAccess(port)
	if err != nil {
		return nil, err
	}
	if err := access.publish(gate); err != nil {
		return nil, err
	}
	return func() bool {
		current, err := readTTYAccess(port)
		if err == nil && access.sameNode(current) && !access.equal(current) {
			if err := current.publish(gate); err == nil {
				access = current
			}
		}
		return changed()
	}, nil
}

// A seat ACL may be revoked while the Agent holds an open tty. Retire the
// published listener when its device node or permission metadata has changed.
type guardedListener struct {
	*net.UnixListener
	port   string
	opened ttyAccess
}

func guardEndpoint(l net.Listener, port string) (net.Listener, error) {
	raw, ok := l.(*net.UnixListener)
	if !ok {
		l.Close()
		return nil, fmt.Errorf("the system USB endpoint requires a Unix socket")
	}
	opened, err := readTTYAccess(port)
	if err != nil {
		l.Close()
		return nil, err
	}
	return &guardedListener{UnixListener: raw, port: port, opened: opened}, nil
}

func (g *guardedListener) Accept() (net.Conn, error) {
	for {
		// A user newly granted tty access cannot connect to the old socket
		// to trigger revalidation. Also check while the listener is idle.
		if err := g.SetDeadline(time.Now().Add(time.Second)); err != nil {
			return nil, err
		}
		c, err := g.UnixListener.Accept()
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, err
		}
		current, accessErr := readTTYAccess(g.port)
		if accessErr != nil || !g.opened.equal(current) {
			if c != nil {
				c.Close()
			}
			return nil, ErrDeviceAccessChanged
		}
		if err == nil {
			return c, nil
		}
	}
}
