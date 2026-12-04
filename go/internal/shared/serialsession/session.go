// Package serialsession arbitrates foreground WendyCom and installer sessions
// with a background carrier. A board without a carrier needs only its gate.
package serialsession

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/useripc"
)

type Board struct {
	Port, ID string
	instance os.FileInfo
}
type usbPort struct{ Name, VID, SerialNumber string }

// Resolve uses the USB descriptor across tty renumbering. Ambiguous or absent
// serial numbers are usable only at the explicitly selected path.
func Resolve(path string) Board {
	canonical := path
	if runtime.GOOS == "windows" {
		canonical = strings.ToUpper(path)
	} else if p, err := filepath.EvalSymlinks(path); err == nil {
		canonical = p
	}
	instance, _ := os.Stat(canonical)
	b := Board{Port: canonical, ID: "port:" + canonical, instance: instance}
	ports, err := usbPorts()
	if err != nil {
		return b
	}
	for _, p := range ports {
		if p.Name != canonical || p.SerialNumber == "" {
			continue
		}
		for _, other := range ports {
			if other.Name != p.Name && other.VID == p.VID && other.SerialNumber == p.SerialNumber {
				return b
			}
		}
		b.ID = "usb:" + strings.ToLower(p.VID) + ":" + p.SerialNumber
		break
	}
	return b
}

// CurrentPort follows only the selected USB serial number. If the OS exposes
// no unique identity, the original explicitly selected device path is required.
func (b Board) CurrentPort() (string, error) {
	if !strings.HasPrefix(b.ID, "usb:") {
		if b.instance != nil {
			current, err := os.Stat(b.Port)
			if err != nil {
				return "", err
			}
			if !os.SameFile(b.instance, current) {
				return "", errors.New("selected USB device was replaced")
			}
		}
		return b.Port, nil
	}
	ports, err := usbPorts()
	if err != nil {
		return "", err
	}
	match := ""
	for _, p := range ports {
		if "usb:"+strings.ToLower(p.VID)+":"+p.SerialNumber != b.ID {
			continue
		}
		if match != "" {
			return "", errors.New("selected USB serial number is ambiguous")
		}
		match = p.Name
	}
	if match == "" {
		return "", fmt.Errorf("selected USB board is absent: %w", os.ErrNotExist)
	}
	return match, nil
}

type Lease struct {
	Board         Board
	socket        string
	privateSocket string
	file          *os.File
	system        bool
}

func locate(path string) (*Lease, error) {
	b := Resolve(path)
	sum := sha256.Sum256([]byte(b.ID))
	name := fmt.Sprintf("%x", sum[:12])
	dir, system, err := systemDirectory(b.Port, name)
	if err != nil {
		return nil, err
	}
	current, err := user.Current()
	if err != nil {
		return nil, err
	}
	owner := sha256.Sum256([]byte(current.Uid))
	private := filepath.Join(os.TempDir(), fmt.Sprintf("wendy-usb-%x", owner[:6]))
	if err := os.Mkdir(private, 0700); err == nil {
		if err := useripc.EnsureDirectory(private); err != nil {
			return nil, err
		}
	} else if !os.IsExist(err) {
		return nil, err
	}
	st, err := os.Lstat(private)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("invalid USB broker directory")
	}
	if err := useripc.ValidateDirectory(private); err != nil {
		return nil, err
	}
	if !system {
		dir = private
	}
	lockPath := filepath.Join(dir, name+".lock")
	flags := os.O_RDWR
	if !system {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(lockPath, flags, 0600)
	if err != nil {
		return nil, err
	}
	return &Lease{Board: b, privateSocket: filepath.Join(private, name+".sock"), socket: filepath.Join(dir, name+".sock"), file: f, system: system}, nil
}

var ErrBusy = errors.New("USB board is reserved by another operation")

// Observe dials the live owner without taking the foreground gate. Discovery
// remains available while a management session holds that gate.
func Observe(ctx context.Context, path string) (net.Conn, error) {
	l, err := locate(path)
	if err != nil {
		return nil, err
	}
	defer l.Close()
	return l.Dial(ctx)
}

func TryAcquire(path string) (*Lease, error) {
	l, err := locate(path)
	if err != nil {
		return nil, err
	}
	ok, err := flock.TryLock(l.file)
	if !ok || err != nil {
		l.Close()
		if err == nil {
			err = ErrBusy
		}
		return nil, err
	}
	return l, nil
}
func Acquire(ctx context.Context, path string) (*Lease, error) {
	l, err := locate(path)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ok, err := flock.TryLock(l.file)
		if err != nil {
			l.Close()
			return nil, err
		}
		if ok {
			if _, err := l.Board.CurrentPort(); err != nil {
				l.Close()
				return nil, err
			}
			return l, nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	l.Close()
	return nil, ctx.Err()
}
func (l *Lease) Close() error { return l.file.Close() }

// Dial returns nil when the board has no live carrier.
func (l *Lease) Dial(ctx context.Context) (net.Conn, error) {
	c, err := dialEndpoint(ctx, l.socket, l.system)
	if c == nil && err == nil && l.system && l.privateSocket != l.socket {
		return dialEndpoint(ctx, l.privateSocket, false)
	}
	return c, err
}

func dialEndpoint(ctx context.Context, path string, system bool) (net.Conn, error) {
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("invalid USB session endpoint")
		}
		if !system {
			if err = useripc.ValidateFile(path, true); err != nil {
				return nil, err
			}
		}
	}
	c, err := useripc.Dial(ctx, path)
	if err != nil && absentEndpoint(err) {
		return nil, nil
	}
	return c, err
}

func (l *Lease) Listen() (net.Listener, error) {
	shared := l.system && os.Geteuid() == 0
	path := l.privateSocket
	if shared {
		path = l.socket
	}
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(path)
		if err == nil && info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("unsafe USB endpoint %s", path)
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	listener, err := useripc.Listen(path)
	if err != nil {
		return nil, err
	}
	if shared {
		guard, err := guardEndpoint(listener, l.Board.Port)
		if err != nil {
			return nil, err
		}
		listener = guard
		if err := shareEndpoint(l.Board.Port, path); err != nil {
			listener.Close()
			return nil, err
		}
	}
	return listener, nil
}

const (
	Manage   byte = 1
	Release  byte = 2
	Identify byte = 3
)

func Request(ctx context.Context, c net.Conn, op byte) error {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if _, err := c.Write([]byte{op}); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return err
	}
	if ack[0] != op {
		return errors.New("unexpected USB session broker response")
	}
	return ctx.Err()
}

type flashKey struct{}

func ReserveFlash(ctx context.Context, port string) (context.Context, *Lease, error) {
	l, err := Acquire(ctx, port)
	if err != nil {
		return ctx, nil, err
	}
	c, err := l.Dial(ctx)
	if err == nil && c != nil {
		err = Request(ctx, c, Release)
		c.Close()
	}
	if err != nil {
		l.Close()
		return ctx, nil, err
	}
	return context.WithValue(ctx, flashKey{}, l), l, nil
}
func Reserved(ctx context.Context) *Lease {
	l, _ := ctx.Value(flashKey{}).(*Lease)
	return l
}
