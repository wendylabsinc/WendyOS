//go:build linux

package bleprovider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
	"github.com/wendylabsinc/wendy/go/internal/agent/btradio"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const (
	bluezName              = "org.bluez"
	adapterInterface       = "org.bluez.Adapter1"
	deviceInterface        = "org.bluez.Device1"
	advertManagerInterface = "org.bluez.LEAdvertisingManager1"
	advertInterface        = "org.bluez.LEAdvertisement1"
	advertPath             = dbus.ObjectPath("/org/wendy/net/advertisement")
)

var errBlueZOwnerChanged = errors.New("BlueZ service owner changed")

// BlueZ loses per-client discovery and advertisement registrations when its
// daemon restarts. GetManagedObjects can succeed against the new daemon, so a
// successful scan alone cannot tell the provider that it must register again.
func bluezOwner(ctx context.Context, bus *dbus.Conn) (string, error) {
	var owner string
	err := bus.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, bluezName).Store(&owner)
	if err != nil {
		return "", fmt.Errorf("BlueZ service owner: %w", err)
	}
	if owner == "" {
		return "", errors.New("BlueZ service has no owner")
	}
	return owner, nil
}

func verifyBlueZOwner(expected, current string) error {
	if expected == "" || current == "" || expected != current {
		return fmt.Errorf("%w: %q -> %q", errBlueZOwnerChanged, expected, current)
	}
	return nil
}

type managedObjects map[dbus.ObjectPath]map[string]map[string]dbus.Variant

type candidate struct {
	hint                 [4]byte
	address, addressType string
	path                 dbus.ObjectPath
	psm                  uint16
}

func candidates(objects managedObjects, adapter dbus.ObjectPath, uuid, networkName string, self meshid.Device) []candidate {
	peers := make(map[string]candidate)
	for path, ifaces := range objects {
		if !strings.HasPrefix(string(path), string(adapter)+"/dev_") {
			continue
		}
		props, ok := ifaces[deviceInterface]
		if !ok {
			continue
		}
		adv, ok := matchingServiceData(serviceData(props["ServiceData"]), uuid, networkName)
		if !ok {
			continue
		}
		peer, ok := candidateFromProperties(path, props, adv, self)
		if ok {
			peers[peer.key()] = peer
		}
	}
	out := make([]candidate, 0, len(peers))
	for _, p := range peers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out
}

func candidateFromProperties(path dbus.ObjectPath, props map[string]dbus.Variant, adv Advertisement, self meshid.Device) (candidate, bool) {
	if !adv.NativeAccepting() {
		return candidate{}, false
	}
	// Raw CoC sockets bypass Device1.Connect. Apply BlueZ's local policy
	// equally to binary service data and live local-name candidates.
	if policy, present := props["Blocked"]; present {
		blocked, valid := policy.Value().(bool)
		if !valid || blocked {
			return candidate{}, false
		}
	}

	address, ok := variantString(props["Address"])
	if !ok {
		return candidate{}, false
	}
	kind, ok := variantString(props["AddressType"])
	if !ok {
		return candidate{}, false
	}
	if _, _, err := parseAddress(address, kind, adv.PSM); err != nil {
		return candidate{}, false
	}
	return candidate{hint: adv.DeviceHint, address: address, addressType: kind, path: path, psm: adv.PSM}, true
}

func variantString(v dbus.Variant) (string, bool) {
	s, ok := v.Value().(string)
	return s, ok && s != ""
}
func serviceData(v dbus.Variant) map[string][]byte {
	out := make(map[string][]byte)
	switch data := v.Value().(type) {
	case map[string]dbus.Variant:
		for key, value := range data {
			if b, ok := value.Value().([]byte); ok {
				out[key] = b
			}
		}
	case map[string][]byte:
		for key, value := range data {
			out[key] = value
		}
	}
	return out
}

func getManaged(ctx context.Context, bus *dbus.Conn) (managedObjects, error) {
	var objects managedObjects
	err := bus.Object(bluezName, "/").CallWithContext(ctx, "org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objects)
	return objects, err
}

func selectAdapter(ctx context.Context, bus *dbus.Conn, requested string) (dbus.ObjectPath, error) {
	objects, err := getManaged(ctx, bus)
	if err != nil {
		return "", fmt.Errorf("BlueZ adapters: %w", err)
	}
	var paths []string
	for path, ifaces := range objects {
		if _, ok := ifaces[adapterInterface]; !ok {
			continue
		}
		if _, ok := ifaces[advertManagerInterface]; !ok {
			continue
		}
		paths = append(paths, string(path))
	}
	sort.Strings(paths)
	for _, path := range paths {
		if requested == "" || requested == path {
			return dbus.ObjectPath(path), nil
		}
	}
	return "", fmt.Errorf("%w: no BlueZ adapter supports both LE advertising and discovery", localmesh.ErrNoCarrierHardware)
}

func adapterL2Address(ctx context.Context, bus *dbus.Conn, adapter dbus.ObjectPath, psm uint16) (l2addr, error) {
	var properties map[string]dbus.Variant
	if err := bus.Object(bluezName, adapter).CallWithContext(ctx, "org.freedesktop.DBus.Properties.GetAll", 0, adapterInterface).Store(&properties); err != nil {
		return l2addr{}, fmt.Errorf("BLE adapter identity: %w", err)
	}
	address, _ := variantString(properties["Address"])
	kind, _ := variantString(properties["AddressType"])
	local, mac, err := parseAddress(address, kind, psm)
	if err != nil || mac == ([6]byte{}) {
		return l2addr{}, fmt.Errorf("BLE adapter %s has invalid identity address %q/%q", adapter, address, kind)
	}
	return local, nil
}

type advertisement struct{}

func (*advertisement) Release() *dbus.Error { return nil }

func advertisementProperties(uuid string, payload []byte) map[string]*prop.Prop {
	properties := map[string]*prop.Prop{
		"Type":        {Value: "peripheral", Writable: false, Emit: prop.EmitFalse},
		"ServiceData": {Value: map[string]dbus.Variant{uuid: dbus.MakeVariant(payload)}, Writable: false, Emit: prop.EmitFalse},
		// NOTE (golden16): MinInterval/MaxInterval 160/320 reverted — BlueZ
		// 5.87 on Jetson/BE202 rejects the advertisement outright
		// ("Failed to parse advertisement", carrier down fleet-wide on
		// golden15). Scan governor in provider_linux.go is retained.
	}
	return properties
}

// registrationError distinguishes an advertising failure from an error
// powering the adapter or starting discovery, without losing the D-Bus cause.
type registrationError struct {
	Adapter dbus.ObjectPath
	Err     error
}

func (e *registrationError) Error() string { return e.Err.Error() }
func (e *registrationError) Unwrap() error { return e.Err }

// FailedAdvertisementIndex identifies the selected adapter only when
// BlueZ rejected registration. Power, parse and discovery errors are distinct.
func FailedAdvertisementIndex(err error) int {
	var registration *registrationError
	if !errors.As(err, &registration) {
		return -1
	}
	var failure dbus.Error
	if !errors.As(registration.Err, &failure) {
		var ptr *dbus.Error
		if !errors.As(registration.Err, &ptr) || ptr == nil {
			return -1
		}
		failure = *ptr
	}
	if failure.Name != "org.bluez.Error.Failed" || failure.Error() != "Failed to register advertisement" {
		return -1
	}
	index, err := adapterHCIIndex(registration.Adapter)
	if err != nil || index == 0xffff {
		return -1
	}
	return index
}

func setupBlueZ(ctx context.Context, bus *dbus.Conn, adapter dbus.ObjectPath, uuid string, payload []byte) error {
	obj := bus.Object(bluezName, adapter)
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, adapterInterface, "Powered", dbus.MakeVariant(true)).Err; err != nil {
		return fmt.Errorf("powering BLE adapter: %w", err)
	}
	if err := bus.Export(&advertisement{}, advertPath, advertInterface); err != nil {
		return err
	}
	properties := advertisementProperties(uuid, payload)
	if err := btradio.ApplyAdvertisement(ctx, bus, adapter, advertPath, advertInterface, "wendy-net", properties); err != nil {
		return &registrationError{Adapter: adapter, Err: err}
	}

	if err := obj.CallWithContext(ctx, adapterInterface+".SetDiscoveryFilter", 0, meshDiscoveryFilter()).Err; err != nil {
		_ = obj.CallWithContext(ctx, advertManagerInterface+".UnregisterAdvertisement", 0, advertPath).Err
		return fmt.Errorf("setting BLE discovery filter: %w", err)
	}
	if err := obj.CallWithContext(ctx, adapterInterface+".StartDiscovery", 0).Err; err != nil {
		_ = obj.CallWithContext(ctx, advertManagerInterface+".UnregisterAdvertisement", 0, advertPath).Err
		return fmt.Errorf("starting BLE discovery: %w", err)
	}
	return nil
}

func cleanupBlueZ(bus *dbus.Conn, adapter dbus.ObjectPath, logger *zap.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	obj := bus.Object(bluezName, adapter)
	if err := stoppedDiscoveryResult(obj.CallWithContext(ctx, adapterInterface+".StopDiscovery", 0).Err); err != nil {
		logger.Debug("BLE StopDiscovery failed", zap.Error(err))
	}
	if err := obj.CallWithContext(ctx, advertManagerInterface+".UnregisterAdvertisement", 0, advertPath).Err; err != nil {
		logger.Debug("BLE UnregisterAdvertisement failed", zap.Error(err))
	}
}

func (p candidate) key() string {
	return strings.ToLower(strings.TrimSpace(p.addressType)) + ":" + strings.ToUpper(strings.TrimSpace(p.address))
}
