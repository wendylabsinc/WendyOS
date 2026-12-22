package carriers

import (
	"context"
	"errors"

	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func bluetoothSource(self meshid.Device, preflight func(context.Context) error) Source {
	return func(ctx context.Context, emit func([]Candidate)) error {
		// Name-only fallback packets may omit the tenant UUID. The bounded backend
		// scans all reports, then the protocol/network filter runs on live bytes.
		// Bound adapter setup while allowing a successful scan to keep running.
		scanCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		startup := time.AfterFunc(5*time.Second, cancel)
		// The backend writes this before closing updates. Receive the close
		// before reading it, including when the scanner stops after startup.
		var scanErr error
		updates, err := scan.DiscoverBluetoothContinuous(scanCtx, scan.Options{
			MaxDevices: 256,
			Preflight:  preflight,
			OnError:    func(err error) { scanErr = err },
		})
		// The stream closes after the platform scanner releases the adapter.
		if updates != nil {
			defer func() {
				cancel()
				for range updates {
				}
			}()
		}
		if !startup.Stop() {
			return context.DeadlineExceeded
		}
		if err != nil {
			return err
		}
		ReportSourceReady(ctx, BLE, true)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case devices, ok := <-updates:
				if !ok {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					var failure scan.Failure
					if errors.As(scanErr, &failure) {
						return failure
					}
					return scan.DiscoveryStopped
				}
				emit(bleCandidates(devices, self, time.Now()))
			}
		}
	}
}
