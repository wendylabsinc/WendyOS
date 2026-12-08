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
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/useripc"
)

type Board struct {
	Port, ID string
	instance portInstance
}
type portInstance struct {
	node     os.FileInfo
	com      bool
	deviceID string
	arrival  uint64
}

func (p portInstance) matches(current portInstance) bool {
	if p.com || current.com {
		return p.com && current.com && p.deviceID != "" && p.deviceID == current.deviceID && p.arrival != 0 && p.arrival == current.arrival
	}
	if p.node == nil || current.node == nil {
		return p.node == nil && current.node == nil
	}
	return os.SameFile(p.node, current.node)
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
	b := Board{Port: canonical, ID: "port:" + canonical}
	ports, _ := usbPorts()
	for _, p := range ports {
		if p.Name != canonical || p.SerialNumber == "" {
			continue
		}
		duplicate := slices.ContainsFunc(ports, func(other usbPort) bool {
			return other.Name != p.Name && strings.EqualFold(other.VID, p.VID) && other.SerialNumber == p.SerialNumber
		})
		if !duplicate {
			b.ID = "usb:" + strings.ToLower(p.VID) + ":" + p.SerialNumber
			return b
		}
		break
	}
	b.instance, _ = readPortInstance(canonical)
	return b
}

// MatchesPort checks the physical selection before using a freshly opened
// path. A board without a unique serial must still own the original tty node.
func (b Board) MatchesPort(path string) bool {
	current := Resolve(path)
	if current.ID != b.ID {
		return false
	}
	if strings.HasPrefix(b.ID, "usb:") {
		return true
	}
	return b.instance.matches(current.instance)
}

// CurrentPort follows only the selected USB serial number. If the OS exposes
// no unique identity, the original explicitly selected device path is required.
func (b Board) CurrentPort() (string, error) {
	if !strings.HasPrefix(b.ID, "usb:") {
		if b.instance.node != nil || b.instance.com {
			current, err := readPortInstance(b.Port)
			if err != nil {
				return "", err
			}
			if !b.instance.matches(current) {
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
	Board            Board
	socket           string
	futureSharedGate string // a system Agent can publish this file after selection
	privateSocket    string
	privateGate      *os.File
	sharedGate       *os.File
	hostGate         *os.File
	system           bool
}

func (b Board) gateName() string {
	sum := sha256.Sum256([]byte(b.ID))
	return fmt.Sprintf("%x", sum[:12])
}

func locate(path string) (*Lease, error) {
	b := Resolve(path)
	name := b.gateName()
	dir, system, err := systemDirectory(b.Port, name)
	if err != nil {
		return nil, err
	}
	current, err := user.Current()
	if err != nil {
		return nil, err
	}
	// Independent CLI and broker processes use the same account-owned parent.
	private := filepath.Join(current.HomeDir, ".wendy-usb")
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		// Use the same private gate before and after publishing a shared
		// gate, including when the Agent's home is read-only.
		private = "/run/wendy-usb-root"
	}
	if err := ensurePrivateDirectory(private); err != nil {
		return nil, err
	}
	privateSocketDir := private
	if runtime.GOOS != "windows" && runtime.GOOS != "ios" {
		// Darwin's sockaddr_un fits 103 pathname bytes plus the terminator.
		// Keep the gate in the user's home, even when the socket needs a
		// shorter location shared by independent invocations of the CLI.
		privateSocketDir, err = unixSocketDirectory(private, name)
		if err != nil {
			return nil, err
		}
	}
	var futureSharedGate string
	if !system {
		if dir != "" {
			futureSharedGate = filepath.Join(dir, name+".lock")
		}
		dir = privateSocketDir
	}
	l := &Lease{Board: b, futureSharedGate: futureSharedGate, privateSocket: filepath.Join(privateSocketDir, name+".sock"), socket: filepath.Join(dir, name+".sock"), system: system}
	l.privateGate, err = os.OpenFile(filepath.Join(private, name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if system {
		l.sharedGate, err = os.OpenFile(filepath.Join(dir, name+".lock"), os.O_RDWR, 0600)
		if err != nil {
			l.Close()
			return nil, err
		}
	}
	return l, nil
}

func ensurePrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err == nil {
		return useripc.EnsureDirectory(path)
	} else if !os.IsExist(err) {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("invalid USB broker directory %s", path)
	}
	return useripc.ValidateDirectory(path)
}

func unixSocketDirectory(private, name string) (string, error) {
	if len(filepath.Join(private, name+".sock")) <= 103 {
		return private, nil
	}
	uid := os.Geteuid()
	parent := "/tmp"
	if runtime.GOOS == "linux" {
		runtimeDir := filepath.Join("/run/user", fmt.Sprint(uid))
		if privateSocketDirectoryExists(runtimeDir) {
			parent = runtimeDir
		}
	}
	legacy := filepath.Join("/tmp", fmt.Sprintf("wendy-lite-usb-%d", uid))
	return shortSocketDirectory(private, parent, legacy)
}

func shortSocketDirectory(private, parent, legacy string) (string, error) {
	// Long homes still keep the rendezvous record and its lock in the
	// account-owned directory. A tmp cleaner may remove the referenced
	// directory between logins, so validate it on every lookup.
	record := filepath.Join(private, "socket-directory")
	if dir, err := os.Readlink(record); err == nil && privateSocketDirectoryExists(dir) {
		return dir, nil
	}
	lock, err := os.OpenFile(record+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := flock.Lock(lock); err != nil {
		return "", err
	}
	if dir, err := os.Readlink(record); err == nil {
		if privateSocketDirectoryExists(dir) {
			return dir, nil
		}
		if err := os.Remove(record); err != nil {
			return "", err
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	// Preserve a live older broker when upgrading. Never create or require
	// the predictable legacy name in the shared temporary directory.
	dir := legacy
	if !privateSocketDirectoryExists(legacy) {
		dir, err = os.MkdirTemp(parent, "wendy-lite-usb-")
		if err != nil {
			return "", err
		}
	}
	if err := os.Symlink(dir, record); err != nil {
		if dir != legacy {
			os.Remove(dir)
		}
		return "", err
	}
	return dir, nil
}

func privateSocketDirectoryExists(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && useripc.ValidateDirectory(dir) == nil
}

// ProbeChange returns an observation that survives releasing this lease. A
// parked monitor can check the lock file without touching the serial device.
func (l *Lease) ProbeChange() (func() bool, error) {
	gate := l.privateGate
	if l.sharedGate != nil {
		gate = l.sharedGate
	}
	info, err := gate.Stat()
	if err != nil {
		return nil, err
	}
	path := gate.Name()
	future := l.futureSharedGate
	return func() bool {
		if future != "" {
			// Publication alone is not an enrollment or flash.
			if info, err := os.Stat(future); err == nil && info.Size() > 0 {
				return true
			}
		}
		now, err := os.Stat(path)
		return os.IsNotExist(err) || (err == nil && (now.Size() != info.Size() || !os.SameFile(info, now)))
	}, nil
}

// WatchBoardChange observes flash and enrollment updates without opening the
// tty or acquiring a foreground reservation.
func WatchBoardChange(port string) (func() bool, error) {
	l, err := locate(port)
	if err != nil {
		return nil, err
	}
	defer l.Close()
	return l.ProbeChange()
}

// NotifyBoardChanged advances the generation while the flash or enrollment
// still owns the gate. Signal both scopes if an Agent has published a gate.
func (l *Lease) NotifyBoardChanged() error {
	shared := l.sharedGate
	if l.futureSharedGate != "" {
		// A flash can outlast the first Agent startup. Publish its change to
		// observers that started after our private lease was acquired.
		name := strings.TrimSuffix(filepath.Base(l.futureSharedGate), ".lock")
		dir, published, err := systemDirectory(l.Board.Port, name)
		if err != nil {
			return err
		}
		if published {
			shared, err = os.OpenFile(filepath.Join(dir, name+".lock"), os.O_RDWR, 0)
			if err != nil {
				return err
			}
			defer shared.Close()
		}
	}
	for _, gate := range []*os.File{l.privateGate, shared} {
		if gate != nil {
			info, err := gate.Stat()
			if err != nil {
				return err
			}
			if _, err := gate.WriteAt([]byte{1}, info.Size()); err != nil {
				return err
			}
		}
	}
	return nil
}

// A queued foreground lease can predate the first system Agent. Recheck the
// root-owned directory under the host reservation before taking file locks so
// the succeeding command can request the active owner's management or release.
func (l *Lease) refreshPublishedGate() error {
	if l.futureSharedGate == "" {
		return nil
	}
	name := l.Board.gateName()
	dir, published, err := systemDirectory(l.Board.Port, name)
	if err != nil || !published {
		return err
	}
	gate, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	l.sharedGate = gate
	l.futureSharedGate = ""
	l.system = true
	l.socket = filepath.Join(dir, name+".sock")
	return nil
}

func (l *Lease) tryLock() (bool, error) {
	host, ok, err := tryHostReservation(l.Board)
	if !ok || err != nil {
		return false, err
	}
	if err := l.refreshPublishedGate(); err != nil {
		if host != nil {
			err = errors.Join(err, host.Close())
		}
		return false, err
	}
	ok, err = flock.TryLock(l.privateGate)
	if ok && err == nil && l.sharedGate != nil {
		ok, err = flock.TryLock(l.sharedGate)
		if !ok || err != nil {
			err = errors.Join(err, flock.Unlock(l.privateGate))
		}
	}
	if ok && err == nil {
		l.hostGate = host
	} else if host != nil {
		err = errors.Join(err, host.Close())
	}
	return ok, err
}

// ErrDeviceAccessChanged retires the old system endpoint and its clients.
var ErrDeviceAccessChanged = errors.New("USB device or its access permissions changed")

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
	ok, err := l.tryLock()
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
		ok, err := l.tryLock()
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
func (l *Lease) Close() error {
	err := l.privateGate.Close()
	if l.sharedGate != nil {
		err = errors.Join(err, l.sharedGate.Close())
	}
	if l.hostGate != nil {
		err = errors.Join(err, l.hostGate.Close())
	}
	return err
}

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

// FlashReserveWait bounds how long an installer waits for another foreground
// command or a carrier's setup to free the selected board.
var FlashReserveWait = 30 * time.Second

func ReserveFlash(ctx context.Context, selected Board) (context.Context, *Lease, error) {
	port, err := selected.CurrentPort()
	if err != nil {
		return ctx, nil, err
	}
	wait, cancel := context.WithTimeout(ctx, FlashReserveWait)
	l, err := Acquire(wait, port)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("%s: %w", port, ErrBusy)
	}
	if err != nil {
		return ctx, nil, err
	}
	// The gate may have been occupied while the original board left. Never
	// release a carrier or pass a replacement board to the ROM writer.
	if l.Board.ID != selected.ID || !selected.MatchesPort(port) {
		l.Close()
		return ctx, nil, errors.New("selected USB device changed before flashing")
	}
	l.Board = selected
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
