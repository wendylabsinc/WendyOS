// Package liteusb maintains outgoing mesh links to locally attached native
// Wendy Lite serial devices. Each present port owns its probe and retry timer.
package liteusb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
)

var errHandoff = errors.New("USB released for installer")

var errUnenrolled = errors.New("Lite USB board is not enrolled")

type admittedKey struct{}

// MarkAdmitted publishes the tenant of a USB identity only after the routing
// node has verified and installed this incarnation of the carrier.
func MarkAdmitted(ctx context.Context) {
	if flag, ok := ctx.Value(admittedKey{}).(*atomic.Bool); ok {
		flag.Store(true)
	}
}

// Attach receives the untrusted identity hint from WendyCom. The host must
// authenticate that peer with its own mesh TLS role before admitting the link.
type Attach func(ctx context.Context, port string, peer meshid.Device, stream net.Conn) error

// Run joins every worker and releases every serial port on cancellation.
func Run(ctx context.Context, self meshid.Device, attach Attach, report func(error)) {
	run(ctx, discovery.ResolveESP32SerialPorts, 5*time.Second, 30*time.Second,
		func(ctx context.Context, path string) error { return connect(ctx, path, self, attach) }, report)
}

func connect(ctx context.Context, path string, self meshid.Device, attach Attach) error {
	gate, err := serialsession.Acquire(ctx, path)
	if err != nil {
		return err
	}
	defer func() {
		if gate != nil {
			gate.Close()
		}
	}()
	// An Agent and an operator on the same host may discover the same board.
	existing, err := gate.Dial(ctx)
	if err != nil {
		return err
	}
	if existing != nil {
		existing.Close()
		return errors.New("USB carrier already owned on this host")
	}
	client := liteclient.NewWendyLiteClient()
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.ConnectToUSBRelay(setup, path); err != nil {
		return err
	}
	defer client.Close()
	if !gate.Board.MatchesPort(path) {
		return errors.New("USB device changed during carrier setup")
	}
	child, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	closeOnCancel := context.AfterFunc(child, func() { client.Close() })
	defer closeOnCancel()
	identity, err := client.GetDeviceIdentity(3 * time.Second)
	if err != nil {
		return err
	}
	if identity.EnrolledDeviceID == "" {
		return errUnenrolled
	}
	peer, err := meshid.ParseDevice(self.Tenant(), identity.EnrolledDeviceID)
	if err != nil || peer == self {
		return errors.New("Lite USB needs another enrolled device")
	}
	stream, err := client.OpenUSBMesh(child)
	if err != nil {
		return err
	}
	defer stream.Close()
	listener, err := gate.Listen()
	if err != nil {
		return err
	}
	var admitted atomic.Bool
	child = context.WithValue(child, admittedKey{}, &admitted)
	released := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		serveForeground(child, listener, client, identity, self.Tenant().String(), &admitted, stop, released)
	}()
	gate.Close()
	gate = nil
	err = attach(child, path, peer, stream)
	stop(nil)
	listener.Close()
	stream.Close()
	client.Close()
	close(released)
	<-served
	if errors.Is(context.Cause(child), errHandoff) {
		return errHandoff
	}
	return err
}

// RequestRelease acknowledges only after the carrier worker has closed the
// USB stream, serial client and descriptor. The installer holds the board gate.
func serveForeground(ctx context.Context, l net.Listener, c *liteclient.WendyLiteClient, identity *liteclient.DeviceIdentity, tenant string, admitted *atomic.Bool, stop context.CancelCauseFunc, released <-chan struct{}) {
	var workers sync.WaitGroup
	session := make(chan struct{}, 1)
	defer workers.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			stop(err)
			return
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var op [1]byte
			if _, err := io.ReadFull(conn, op[:]); err != nil {
				return
			}
			conn.SetReadDeadline(time.Time{})
			if op[0] == serialsession.Identify {
				conn.SetWriteDeadline(time.Now().Add(time.Second))
				if _, err := conn.Write(op[:]); err == nil {
					snapshot := *identity
					if admitted.Load() {
						snapshot.TenantID = tenant
					}
					json.NewEncoder(conn).Encode(snapshot)
				}
				return
			}
			select {
			case session <- struct{}{}:
				defer func() { <-session }()
			case <-ctx.Done():
				return
			}
			if ctx.Err() != nil {
				return
			}
			switch op[0] {
			case serialsession.Manage:
				c.ServeUSBManagement(ctx, conn, func() { stop(errHandoff) })
			case serialsession.Release:
				stop(errHandoff)
				<-released
				conn.SetWriteDeadline(time.Now().Add(time.Second))
				conn.Write(op[:])
			}
		}()
	}
}

type portWorker struct {
	stop context.CancelFunc
	done chan struct{}
}

func run(parent context.Context, list func() ([]discovery.SerialPortInfo, error), poll, backoff time.Duration,
	connect func(context.Context, string) error, report func(error)) {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	ports := make(map[string]portWorker)
	for ctx.Err() == nil {
		delay := poll
		current, err := list()
		if err != nil {
			report(err)
			delay = backoff
		} else {
			present := make(map[string]bool, len(current))
			for _, port := range current {
				if port.Port != "" && port.Transport == discovery.SerialTransportNativeUSB {
					present[port.Port] = true
				}
			}
			for path, worker := range ports {
				if !present[path] {
					worker.stop()
				}
				select {
				case <-worker.done:
					delete(ports, path)
				default:
				}
			}
			for path := range present {
				if _, exists := ports[path]; exists {
					continue
				}
				child, stop := context.WithCancel(ctx)
				worker := portWorker{stop: stop, done: make(chan struct{})}
				ports[path] = worker
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer close(worker.done)
					for child.Err() == nil {
						err := connect(child, path)
						if child.Err() != nil {
							return
						}
						if errors.Is(err, errHandoff) {
							continue
						}
						if err != nil {
							report(fmt.Errorf("%s: %w", path, err))
						}
						retry := backoff
						if errors.Is(err, errUnenrolled) {
							retry = time.Minute
						}
						timer := time.NewTimer(retry)
						select {
						case <-child.Done():
							timer.Stop()
							return
						case <-timer.C:
						}
					}
				}()
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
