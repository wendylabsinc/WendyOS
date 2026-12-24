package discovery

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// DiscoverLite scans for USB and LAN boards in parallel. Bluetooth requires
// a continuous scan and is intentionally excluded from this bounded snapshot.
func DiscoverLite(ctx context.Context) ([]models.ExternalDevice, error) {
	sd := NewSerialDiscovery()
	sd.StartScan(0)

	services, err := BrowseMDNSServices(ctx, WendyLiteServiceType, 3*time.Second)
	if err != nil {
		return nil, err
	}

	// WaitForIdle, not Devices: StartScan returns immediately and probes in
	// the background, so reading Devices() right after the mDNS browse above
	// races that pass's own per-port handshake budget against this unrelated
	// fixed window — on a cold first-plug-in the probe can still be running
	// when this reads, silently dropping a genuinely connected, responsive
	// board (WDY-2319). Bounded independently of ctx so a caller with no
	// deadline can't block here forever on a wedged serial port.
	serialCtx, cancel := context.WithTimeout(ctx, LiteSerialIdleTimeout)
	defer cancel()

	var devices []models.ExternalDevice
	for _, svc := range services {
		if !ConnectableLiteService(svc) {
			continue
		}
		devices = append(devices, LiteMDNSDevice(svc))
	}
	usable := len(devices)
	for _, dev := range sd.WaitForIdle(serialCtx) {
		if !dev.Busy {
			usable++
		}
		devices = append(devices, LiteSerialDevice(dev))
	}

	// With nothing usable, a board that is connected but whose port is held
	// open by something else (see ContendedPorts) is the whole story — the
	// exact shape of WDY-2319. Say so, rather than hand a one-shot caller a
	// lone busy row to auto-select. Next to usable devices the busy board
	// stays in the list as its own row.
	if usable == 0 {
		if ports := sd.ContendedPorts(); len(ports) > 0 {
			return nil, contendedPortsError(ports)
		}
	}

	return devices, nil
}

// contendedPortsError explains that ESP32 serial ports were found but every
// one of them is currently held open by something else, so no Wendy Lite
// identity handshake could even be attempted.
func contendedPortsError(ports []string) error {
	verb := "it"
	countPrefix := "an ESP32 serial port"
	if len(ports) > 1 {
		verb = "them"
		countPrefix = fmt.Sprintf("%d ESP32 serial ports", len(ports))
	}
	return fmt.Errorf(
		"found %s but couldn't open %s: %s %s in use by another process (e.g. a running `wendy device camera view` or `wendy run`) — stop it and try again",
		countPrefix, verb, strings.Join(ports, ", "), pluralIs(len(ports)),
	)
}

// pluralIs returns the correct copula for the port count in contendedPortsError.
func pluralIs(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// LiteSerialIdleTimeout bounds DiscoverLite' wait for the serial probe pass it
// just kicked off. Generous relative to the identity handshake's own 3s
// per-port budget (see probeIdentityFn) to leave real margin for port
// enumeration and USB/serial connect overhead — the absence of that margin
// was the root cause of WDY-2319.
const LiteSerialIdleTimeout = 8 * time.Second

// LiteMDNSDevice maps a resolved _wendy-lite._tcp mDNS service to an
// ExternalDevice.
func LiteMDNSDevice(svc MDNSService) models.ExternalDevice {
	deviceId := svc.TXTRecords["id"]
	if deviceId == "" {
		deviceId = svc.TXTRecords["name"]
	}
	if deviceId == "" {
		deviceId = svc.Hostname
	}
	displayName := svc.TXTRecords["displayname"]
	if displayName == "" {
		displayName = svc.InstanceName
	}
	if displayName == "" {
		displayName = svc.Hostname
	}
	// The PKI pin target is the device id in the principal an enrolled board
	// advertises, never id=, which older firmware sets to its hardware id.
	var enrolledDeviceID string
	if identity, err := certs.ParseDevicePrincipal(LANDeviceFromWendyLiteService(svc).PrincipalURI); err == nil {
		enrolledDeviceID = identity.EntityID
	}
	return models.ExternalDevice{
		ID:          fmt.Sprintf("wendy-lite:%s", svc.Hostname),
		DisplayName: SanitiseDisplayName(displayName),
		ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{
			"type":     "LAN",
			"deviceId": deviceId,
			"name":     svc.TXTRecords["name"],
			"hostname": svc.Hostname,
			"ip":       svc.IPAddress,
			"port":     fmt.Sprintf("%d", svc.Port),
			"mtls":     fmt.Sprintf("%t", svc.TXTRecords["mtls"] == "true"),
			"tenantId": svc.TXTRecords["tenant"],
			"orgId":    svc.TXTRecords["orgid"],
			"assetId":  svc.TXTRecords["assetid"],
			// Set only from a principal inside the advertised tenant.
			"enrolledDeviceId": enrolledDeviceID,
		},
		IsWendyDevice: true,
	}
}

// ConnectableLiteService rejects incomplete/stale DNS-SD records. The
// Wendy Lite LAN connector requires both an IP and a port; presenting a row
// without them creates a blank-address "LAN" device that can never be
// selected successfully (commonly an offline device lingering in the macOS
// mDNSResponder cache).
func ConnectableLiteService(svc MDNSService) bool {
	return svc.IPAddress != "" && svc.Port > 0
}

// LiteSerialDevice maps a serial-port ESP32 device to an ExternalDevice.
// An unresponsive device — one that matched the ESP32 USB VID/PID but never
// completed the Wendy Lite identity handshake, because no compatible firmware
// is installed yet — is still surfaced rather than dropped, marked with
// ConnectionInfo["needsInstall"] so `wendy run` can offer to flash Wendy Lite
// onto it instead of silently ignoring the board.
//
// A busy device — its port is held by another process — is surfaced too, but
// with ConnectionInfo["busy"] instead: nothing is known about its firmware, so
// it must not be offered an install. Connecting to it retries the port and
// reports who might be holding it (see connectSerialWithRetry).
func LiteSerialDevice(dev SerialDevice) models.ExternalDevice {
	if dev.Busy {
		return models.ExternalDevice{
			ID:          fmt.Sprintf("wendy-lite:%s", dev.Port),
			DisplayName: fmt.Sprintf("ESP32 (in use by another process) — %s", dev.Port),
			ProviderKey: "wendy-lite",
			ConnectionInfo: map[string]string{
				"type":       "USB",
				"serialPort": dev.Port,
				"busy":       "true",
			},
			IsWendyDevice: true,
		}
	}
	if !dev.Responsive {
		return models.ExternalDevice{
			ID:          fmt.Sprintf("wendy-lite:%s", dev.Port),
			DisplayName: fmt.Sprintf("ESP32 (unflashed) — %s", dev.Port),
			ProviderKey: "wendy-lite",
			ConnectionInfo: map[string]string{
				"type":         "USB",
				"serialPort":   dev.Port,
				"needsInstall": "true",
			},
			IsWendyDevice: true,
		}
	}
	return models.ExternalDevice{
		ID:          fmt.Sprintf("wendy-lite:%s", dev.Port),
		DisplayName: dev.DisplayName,
		ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{
			"type":       "USB",
			"deviceId":   dev.ID,
			"name":       dev.Name,
			"serialPort": dev.Port,
			// deviceId stays the hardware id over USB even once enrolled; the
			// enrolled UUID is what lets this row meet the board's LAN and BLE
			// rows (see ExternalDevice.LiteDedupID).
			"enrolledDeviceId": dev.EnrolledDeviceID,
			"tenantId":         dev.TenantID,
		},
		IsWendyDevice: true,
	}
}
