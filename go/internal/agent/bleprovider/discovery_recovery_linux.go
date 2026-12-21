//go:build linux

package bleprovider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

const (
	// Thor's controller stopped scanning after a successful LE connection
	// while BlueZ still reported Discovering=true. Give ordinary advertising
	// gaps time to recover before recycling our discovery session.
	discoverySilenceLimit  = 45 * time.Second
	discoveryRestartPeriod = 90 * time.Second
)

type discoveryRecovery struct {
	lastMeshSignal time.Time
	lastRestart    time.Time
}

// Discovery failures degrade local readiness without dropping the listener,
// advertisement or existing ACLs. Only a successful discovery operation clears
// this error: a successful cached object read says nothing about controller I/O.
// Called only by the scan loop; peer absence alone is not a local failure.
func (r *runtime) reportDiscoveryHealth(ctx context.Context, err error) {
	r.scanErr = err
	r.publishDiscoveryHealth(ctx)
}

func (r *runtime) publishDiscoveryHealth(ctx context.Context) {
	err := errors.Join(r.controllerErr, r.scanErr, r.reportErr)
	if ctx.Err() != nil {
		return
	}
	r.discoveryErr = err
	if r.cfg.Status != nil {
		r.cfg.Status(localmesh.CarrierStatus{Ready: true, Err: err})
	}
}

func (d *discoveryRecovery) observed(at time.Time) {
	d.lastMeshSignal = at
}

func (d *discoveryRecovery) restartDue(now time.Time, missingPeers bool) bool {
	if !missingPeers || d.lastMeshSignal.IsZero() || now.Before(d.lastMeshSignal) ||
		now.Sub(d.lastMeshSignal) < discoverySilenceLimit ||
		(!d.lastRestart.IsZero() && now.Sub(d.lastRestart) < discoveryRestartPeriod) {
		return false
	}
	d.lastRestart = now // Bound retries even when BlueZ rejects a restart.
	return true
}

func meshDiscoveryFilter() map[string]dbus.Variant {
	return map[string]dbus.Variant{"Transport": dbus.MakeVariant("le"), "DuplicateData": dbus.MakeVariant(true)}
}

// BlueZ owns one discovery session per D-Bus client. These calls use the
// existing agent bus connection, so StopDiscovery releases only our session;
// other clients and existing ACLs are not disconnected.
func restartDiscoverySession(ctx context.Context, call func(context.Context, string, ...any) error) error {
	stopErr := stoppedDiscoveryResult(call(ctx, adapterInterface+".StopDiscovery"))
	filterErr := call(ctx, adapterInterface+".SetDiscoveryFilter", meshDiscoveryFilter())
	// Attempt to restore our session even if BlueZ reported an inconsistent
	// StopDiscovery or rejected the filter update.
	startErr := call(ctx, adapterInterface+".StartDiscovery")
	return errors.Join(wrapDiscoveryError("stop", stopErr), wrapDiscoveryError("filter", filterErr), wrapDiscoveryError("start", startErr))
}

func wrapDiscoveryError(stage string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s BLE discovery: %w", stage, err)
}

func restartBlueZDiscovery(ctx context.Context, bus *dbus.Conn, adapter dbus.ObjectPath) error {
	object := bus.Object(bluezName, adapter)
	return restartDiscoverySession(ctx, func(ctx context.Context, method string, args ...any) error {
		return object.CallWithContext(ctx, method, 0, args...).Err
	})
}

// BlueZ's discovery list is per D-Bus sender. Its exact response for an
// absent caller session means our desired stopped state is already reached,
// even if Adapter1.Discovering is true for another client. Preserve all other
// errors, including an operation still in progress.
func stoppedDiscoveryResult(err error) error {
	matches := func(e dbus.Error) bool {
		if e.Name != "org.bluez.Error.Failed" || len(e.Body) != 1 {
			return false
		}
		message, ok := e.Body[0].(string)
		return ok && message == "No discovery started"
	}
	var pointer *dbus.Error
	if errors.As(err, &pointer) && pointer != nil && matches(*pointer) {
		return nil
	}
	var value dbus.Error
	if errors.As(err, &value) && matches(value) {
		return nil
	}
	return err
}

// stopBlueZDiscovery releases our discovery session; advertising, ACLs, and
// other clients are unaffected.
func stopBlueZDiscovery(ctx context.Context, bus *dbus.Conn, adapter dbus.ObjectPath) error {
	callCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	return stoppedDiscoveryResult(bus.Object(bluezName, adapter).CallWithContext(callCtx, adapterInterface+".StopDiscovery", 0).Err)
}

// startBlueZDiscovery (re)acquires our filtered discovery session.
func startBlueZDiscovery(ctx context.Context, bus *dbus.Conn, adapter dbus.ObjectPath) error {
	callCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	object := bus.Object(bluezName, adapter)
	if err := object.CallWithContext(callCtx, adapterInterface+".SetDiscoveryFilter", 0, meshDiscoveryFilter()).Err; err != nil {
		return fmt.Errorf("setting BLE discovery filter: %w", err)
	}
	return object.CallWithContext(callCtx, adapterInterface+".StartDiscovery", 0).Err
}
