// Package liteusb maintains outgoing mesh links to locally attached native
// Wendy Lite serial devices. Each present port owns its probe and retry timer.
package liteusb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

var errUnenrolled = errors.New("Lite USB board is not enrolled")

// Attach receives the untrusted identity hint from WendyCom. The host must
// authenticate that peer with its own mesh TLS role before admitting the link.
type Attach func(ctx context.Context, port string, peer meshid.Device, stream net.Conn) error

// Run joins every worker and releases every serial port on cancellation.
func Run(ctx context.Context, self meshid.Device, attach Attach, report func(error)) {
	run(ctx, discovery.ResolveESP32SerialPorts, 5*time.Second, 30*time.Second,
		func(ctx context.Context, path string) error { return connect(ctx, path, self, attach) }, report)
}

func connect(ctx context.Context, path string, self meshid.Device, attach Attach) error {
	client := liteclient.NewWendyLiteClient()
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.ConnectToUSBRelay(setup, path); err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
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
	stream, err := client.OpenUSBMesh(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	return attach(ctx, path, peer, stream)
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
