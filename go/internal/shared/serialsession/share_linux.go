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

	"golang.org/x/sys/unix"
)

// The root-owned Agent rendezvous inherits tty read/write admission.
const systemDir = "/run/wendy-lite-usb"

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
		return "", false, nil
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
		return "", false, nil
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
func shareEndpoint(port, path string) error {
	var st unix.Stat_t
	if err := unix.Stat(port, &st); err != nil {
		return err
	}
	if err := os.Chown(path, 0, int(st.Gid)); err != nil {
		return err
	}
	// POSIX ACL entries store a little-endian tag, permissions and ID.
	acl, err := deviceACL(port)
	if err != nil {
		return err
	}
	if acl == nil {
		if err := unix.Removexattr(path, "system.posix_acl_access"); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP) {
			return err
		}
		return os.Chmod(path, os.FileMode(0600|rw(st.Mode>>3)<<3|rw(st.Mode)))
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

// A seat ACL may be revoked while the Agent holds an open tty. Retire the
// published listener when its device node or permission metadata has changed.
type guardedListener struct {
	net.Listener
	port   string
	opened unix.Stat_t
	acl    []byte
}

func guardEndpoint(l net.Listener, port string) (net.Listener, error) {
	g := &guardedListener{Listener: l, port: port}
	if err := unix.Stat(port, &g.opened); err != nil {
		l.Close()
		return nil, err
	}
	acl, err := deviceACL(port)
	if err != nil {
		l.Close()
		return nil, err
	}
	g.acl = acl
	return g, nil
}
func (g *guardedListener) Accept() (net.Conn, error) {
	c, err := g.Listener.Accept()
	if err != nil {
		return nil, err
	}
	var current unix.Stat_t
	err = unix.Stat(g.port, &current)
	acl, aclErr := deviceACL(g.port)
	if err != nil || current.Ino != g.opened.Ino || current.Dev != g.opened.Dev || current.Mode != g.opened.Mode || current.Uid != g.opened.Uid || current.Gid != g.opened.Gid || aclErr != nil || !bytes.Equal(acl, g.acl) {
		c.Close()
		return nil, fmt.Errorf("USB device or its access permissions changed")
	}
	return c, nil
}
