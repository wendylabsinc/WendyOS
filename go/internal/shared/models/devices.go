// Package models defines device types and collections used across the CLI and agent.
package models

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// InterfaceType represents the type of device interface.
type InterfaceType string

const (
	InterfaceMesh      InterfaceType = "mesh"
	InterfaceUSB       InterfaceType = "usb"
	InterfaceEthernet  InterfaceType = "ethernet"
	InterfaceLAN       InterfaceType = "lan"
	InterfaceBluetooth InterfaceType = "bluetooth"
	InterfaceExternal  InterfaceType = "external"
)

// ESP32 USB identifiers (Espressif ESP32 board).
const (
	ESP32VendorID  = "0x303a"
	ESP32ProductID = "0x1001"
)

// USBDevice represents a USB-connected Wendy device.
type USBDevice struct {
	Name              string `json:"name"`
	DisplayName       string `json:"displayName"`
	SerialNumber      string `json:"serialNumber,omitempty"`
	VendorID          string `json:"vendorId"`
	ProductID         string `json:"productId"`
	USBVersion        string `json:"usbVersion,omitempty"`
	MaxPowerMilliamps int    `json:"maxPowerMilliamps,omitempty"`
	Hostname          string `json:"hostname,omitempty"`
	AgentVersion      string `json:"agentVersion,omitempty"`
	IsWendyDevice     bool   `json:"isWendyDevice"`
	// NetworkInterface is the host interface this device's USB network link
	// appears as (e.g. "en11", "enx02a1b2c3d4e5"), when the scan could tell.
	// The link is point-to-point, so a LAN device seen on that interface is
	// this same board.
	NetworkInterface string `json:"networkInterface,omitempty"`
}

func (d USBDevice) HumanReadable() string {
	s := d.Name
	if d.AgentVersion != "" {
		s += " v" + d.AgentVersion
	}
	return strings.TrimSpace(s)
}

// ProbeFailure is a diagnostic from this scan, never persisted in discovery's
// address cache. Code is machine-readable; message and next steps are safe to
// display without exposing raw transport errors.
type ProbeFailure struct {
	Code      string   `json:"code"`
	Message   string   `json:"message"`
	NextSteps []string `json:"next_steps,omitempty"`
}

// LANDevice represents a device discovered via mDNS on the local network.
type LANDevice struct {
	Mesh         bool          `json:"mesh,omitempty"`
	ProbeFailure *ProbeFailure `json:"probeFailure,omitempty"`
	ID           string        `json:"id"`
	DisplayName  string        `json:"displayName"`
	Hostname     string        `json:"hostname"`
	IPAddress    string        `json:"ipAddress,omitempty"`
	// Addresses is the union of every IP this device was seen at across
	// interfaces and sightings (e.g. a WiFi IPv4, a USB link-local, an IPv6),
	// IPAddress-first. It lets the dial ladder try every reachable path when
	// the primary is unreachable; IPAddress stays the primary for display and
	// back-compat.
	Addresses []string `json:"addresses,omitempty"`
	Port      int      `json:"port"`
	IsMTLS    bool     `json:"isMTLS,omitempty"`
	// WiredAddresses are the cable addresses from the device's wired TXT
	// record that have answered mDNS as the device, in this discovery session
	// or an earlier one; a one-off browse carries the record as advertised.
	WiredAddresses []string `json:"wiredAddresses,omitempty"`
	// AssetID is the legacy cloud asset ID from the assetid TXT record; 0 when
	// absent, including devices enrolled directly with a PKI identity.
	AssetID int32 `json:"assetId,omitempty"`
	// MeshName is the device's friendly mesh name from the `name` TXT record
	// (e.g. "brave-dolphin"); empty when unadvertised or pre-mesh.
	MeshName string `json:"meshName,omitempty"`
	// CloudName is the optional Cloud label from the live LAN advertisement.
	CloudName string `json:"cloudName,omitempty"`
	// OrgID is the legacy cloud organization id from the `orgid` TXT record;
	// 0 when absent, including devices enrolled directly with a PKI identity.
	OrgID int32 `json:"orgId,omitempty"`
	// TenantUUID is the PKI tenant that goes with PrincipalURI, or an advertised
	// one with no principal. Authenticate the certificate before authorizing access.
	TenantUUID string `json:"tenantUuid,omitempty"`
	// PrincipalURI is the device identity: advertised, or proved by a discovery
	// probe's TLS handshake. TLS must verify it before it authorizes anything.
	PrincipalURI string `json:"principalUri,omitempty"`
	// Sensorlink is true when Caps contains "sensors" (from the `caps=` TXT
	// record, or the legacy `sensorlink=true` TXT record it supersedes),
	// meaning the device can act as a remote sensor source for pairing.
	Sensorlink bool `json:"sensorlink,omitempty"`
	// Access is the access shape of a device that is not enrolled, from the
	// `access=` TXT record: "open", "closed" or "enrolled"; empty when an
	// older agent does not advertise it.
	Access string `json:"access,omitempty"`
	// Caps is the device's advertised capability list from the `caps=`
	// comma-separated TXT record (e.g. "sensors,foo"); nil when unadvertised.
	Caps []string `json:"caps,omitempty"`
	// WendyLite is true when this sighting came from the `_wendy-lite._tcp`
	// mDNS service (a Wendy Lite/ESP32 board) rather than `_wendyos._udp` (a
	// WendyOS agent). A WendyLite device with IsMTLS speaks WendyCom, never
	// the WendyOS agent's gRPC.
	WendyLite        bool   `json:"wendyLite,omitempty"`
	InterfaceType    string `json:"interfaceType"`
	NetworkInterface string `json:"-"`
	USB              string `json:"usb,omitempty"`
	IsWendyDevice    bool   `json:"isWendyDevice"`
	AgentVersion     string `json:"agentVersion,omitempty"`
	DeviceType       string `json:"deviceType,omitempty"`
	OS               string `json:"os,omitempty"`
	OSVersion        string `json:"osVersion,omitempty"`
	CPUArchitecture  string `json:"cpuArchitecture,omitempty"`
}

func (d LANDevice) HumanReadable() string {
	s := fmt.Sprintf("%s @ %s:%d", d.DisplayName, d.Hostname, d.Port)
	if d.AgentVersion != "" {
		s += " v" + d.AgentVersion
	}
	return strings.TrimSpace(s)
}

// HostKey returns this device's stable cross-transport identity: its lowercased
// mDNS hostname without the trailing ".local" (or ".local.") suffix. This is the
// value BLE advertises verbatim as its local name, so it lets a LAN entry merge
// with the same physical device seen over Bluetooth. Empty when the hostname is
// unknown.
func (d LANDevice) HostKey() string {
	return normalizeHostKey(d.Hostname)
}

// BluetoothDevice represents a Bluetooth-discovered Wendy device.
type BluetoothDevice struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	Name            string `json:"name,omitempty"`
	Address         string `json:"address"`
	RSSI            int    `json:"rssi"`
	IsWendyDevice   bool   `json:"isWendyDevice"`
	AgentVersion    string `json:"agentVersion,omitempty"`
	OS              string `json:"os,omitempty"`
	OSVersion       string `json:"osVersion,omitempty"`
	CPUArchitecture string `json:"cpuArchitecture,omitempty"`
	L2CAPPSM        uint16 `json:"l2capPSM,omitempty"`
}

// IsWendyAgent returns true if this device supports the WendyOS agent
// protobuf-over-L2CAP protocol (as opposed to Wendy Lite GATT provisioning).
func (d BluetoothDevice) IsWendyAgent() bool {
	return d.L2CAPPSM > 0
}

// HostKey returns this device's stable cross-transport identity derived from the
// advertised BLE local name, which WendyOS sets to the raw os.Hostname(). It
// matches LANDevice.HostKey for the same physical device. Empty when no usable
// name was advertised (e.g. the "WendyOS Device" fallback normalizes to a value
// that simply won't match any LAN hostname, leaving the device as its own row).
func (d BluetoothDevice) HostKey() string {
	return normalizeHostKey(d.DisplayName)
}

func (d BluetoothDevice) HumanReadable() string {
	s := d.DisplayName
	if d.AgentVersion != "" {
		s += " v" + d.AgentVersion
	}
	if d.RSSI != 0 {
		s += fmt.Sprintf(" (RSSI: %d)", d.RSSI)
	}
	return strings.TrimSpace(s)
}

// EthernetInterface represents an Ethernet or Wi-Fi interface connected to a Wendy device.
type EthernetInterface struct {
	Name          string `json:"name"`
	DisplayName   string `json:"displayName"`
	IPAddress     string `json:"ipAddress,omitempty"`
	Hostname      string `json:"hostname,omitempty"`
	MACAddress    string `json:"macAddress,omitempty"`
	LinkSpeed     string `json:"linkSpeed,omitempty"`
	IsWendyDevice bool   `json:"isWendyDevice"`
	AgentVersion  string `json:"agentVersion,omitempty"`
}

func (d EthernetInterface) HumanReadable() string {
	parts := []string{fmt.Sprintf("%s @ %s", d.DisplayName, d.Name)}
	if d.AgentVersion != "" {
		parts = append(parts, "v"+d.AgentVersion)
	}
	if d.MACAddress != "" {
		parts = append(parts, "["+d.MACAddress+"]")
	}
	if d.LinkSpeed != "" {
		parts = append(parts, "["+d.LinkSpeed+"]")
	}
	return strings.Join(parts, " ")
}

// DevicesCollection holds all discovered devices across interface types.
type DevicesCollection struct {
	MeshDevices        []MeshDevice        `json:"meshDevices,omitempty"`
	MeshDiscovery      *MeshDiscoveryState `json:"meshDiscovery,omitempty"`
	USBDevices         []USBDevice         `json:"usbDevices"`
	LANDevices         []LANDevice         `json:"lanDevices"`
	BluetoothDevices   []BluetoothDevice   `json:"bluetoothDevices"`
	EthernetInterfaces []EthernetInterface `json:"ethernetDevices"`
	ExternalDevices    []ExternalDevice    `json:"externalDevices,omitempty"`
	// Simulators are the VMs this machine runs itself. Listed apart from
	// LANDevices: they are reached like a LAN device but are not one, and a
	// reader that wants devices on the network must not have to filter them.
	Simulators []LANDevice `json:"simulators,omitempty"`
}

// DiscoveredDevice represents a single physical device that may have been
// discovered via LAN (mDNS), Bluetooth, or both. When the same device appears
// on multiple transports, they are merged into one DiscoveredDevice.
type DiscoveredDevice struct {
	DisplayName     string
	AgentVersion    string
	OS              string
	OSVersion       string
	CPUArchitecture string
	// Sensorlink is copied from LAN.Sensorlink when a LAN sighting is merged
	// in; false when the device has no LAN sighting.
	Sensorlink bool
	// Caps is copied from LAN.Caps when a LAN sighting is merged in; nil when
	// the device has no LAN sighting.
	Caps []string
	// WendyLite is copied from LAN.WendyLite when a LAN sighting is merged in;
	// false when the device has no LAN sighting.
	WendyLite bool
	// IsMTLS is copied from LAN.IsMTLS when a LAN sighting is merged in; false
	// when the device has no LAN sighting.
	IsMTLS bool
	// AssetID and OrgID are copied from the LAN sighting's legacy cloud
	// asset/org TXT records; zero when those records are absent.
	AssetID int32
	OrgID   int32
	// TenantUUID is copied from the LAN sighting's advertised PKI tenant.
	TenantUUID   string
	PrincipalURI string
	// IPAddress is copied from the LAN sighting; empty when the device has no
	// LAN sighting.
	IPAddress string
	// Addresses is copied from the LAN sighting's Addresses union (every IP the
	// device was seen at across interfaces); nil when the device has no LAN
	// sighting. IPAddress is the primary; this is the full set the dial ladder
	// may try.
	Addresses []string

	Mesh      *MeshDevice
	LAN       *LANDevice
	Bluetooth *BluetoothDevice
	Externals []*ExternalDevice
}

// ConnectionTypes returns a human-readable list of available transports,
// e.g. "LAN", "BLE", "USB", "LAN, BLE", "LAN, USB", ...
func (d *DiscoveredDevice) ConnectionTypes() string {
	var types []string
	if d.Mesh != nil {
		if d.Mesh.Platform == "Lite" {
			types = append(types, "WendyNet (Lite)")
		} else {
			types = append(types, "WendyNet")
		}
	}
	if d.LAN != nil {
		if d.LAN.Mesh {
			types = append(types, "Mesh")
		} else {
			types = append(types, "LAN")
		}
	}
	if d.Bluetooth != nil {
		types = append(types, "BLE")
	}
	for _, ext := range d.Externals {
		if ct := ext.ConnectionType(); ct != "" {
			if ct == "Mesh" {
				ct = "WendyNet"
			}
			if ext.ProviderKey == "wendy-lite" {
				types = append(types, ct+" (Lite)")
			} else {
				types = append(types, ct)
			}
		}
	}
	return strings.Join(types, ", ")
}

// DisplayOS identifies Lite devices even when discovery supplies no OS metadata.
func (d *DiscoveredDevice) DisplayOS() string {
	if d.WendyLite || (d.LAN != nil && d.LAN.WendyLite) || (d.Bluetooth != nil && !d.Bluetooth.IsWendyAgent()) {
		return "Wendy Lite"
	}
	for _, ext := range d.Externals {
		if ext.ProviderKey == "wendy-lite" {
			return "Wendy Lite"
		}
	}
	return d.OS
}

// Address returns the best available address for display purposes.
// Prefers the LAN IP/hostname over the BLE address.
func (d *DiscoveredDevice) Address() string {
	if d.LAN != nil {
		if d.LAN.Mesh {
			return d.LAN.Hostname
		}
		if d.LAN.IPAddress != "" {
			return d.LAN.IPAddress
		}
		return d.LAN.Hostname
	}
	for _, ext := range d.Externals {
		if ext == nil || ext.ConnectionInfo == nil {
			continue
		}
		if ip := ext.ConnectionInfo["ip"]; ip != "" {
			return ip
		}
	}
	if d.Mesh != nil {
		return "-"
	}
	if d.Bluetooth != nil {
		return d.Bluetooth.Address
	}
	return ""
}

// Port returns the LAN port if available, or 0.
func (d *DiscoveredDevice) Port() int {
	if d.LAN != nil {
		return d.LAN.Port
	}
	return 0
}

// normalizeHostKey lowercases a name and strips the mDNS ".local" (or ".local.")
// suffix so an mDNS hostname and a BLE local name for the same device produce the
// same key.
func normalizeHostKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, ".local.")
	s = strings.TrimSuffix(s, ".local")
	return s
}

// MergedDevices returns a deduplicated slice of DiscoveredDevice by merging LAN,
// Bluetooth, and wendy-lite entries that refer to the same physical device. LAN
// and Bluetooth entries match when they share a normalized hostname (the stable
// identity BLE and mDNS both carry) or, failing that, a case-insensitive
// DisplayName. wendy-lite entries match only each other, by
// ExternalDevice.LiteDedupID — the same key the device picker dedups them on.
// LAN metadata takes precedence; other transports backfill missing fields.
func (c *DevicesCollection) MergedDevices() []DiscoveredDevice {
	// A device is indexed under every key it can be matched by (hostname and
	// display name), so a later transport finds it regardless of which key it
	// shares. order holds one pointer per physical device to preserve insertion
	// order without double-counting multi-keyed entries.
	byKey := make(map[string]*DiscoveredDevice)
	var order []*DiscoveredDevice

	register := func(d *DiscoveredDevice, keys ...string) {
		for _, k := range keys {
			if k != "" {
				byKey[k] = d
			}
		}
	}
	lookup := func(keys ...string) *DiscoveredDevice {
		for _, k := range keys {
			if k == "" {
				continue
			}
			if d, ok := byKey[k]; ok {
				return d
			}
		}
		return nil
	}

	for i := range c.LANDevices {
		d := &c.LANDevices[i]
		merged := &DiscoveredDevice{
			DisplayName:     d.DisplayName,
			AgentVersion:    d.AgentVersion,
			OS:              d.OS,
			OSVersion:       d.OSVersion,
			CPUArchitecture: d.CPUArchitecture,
			Sensorlink:      d.Sensorlink,
			Caps:            d.Caps,
			WendyLite:       d.WendyLite,
			IsMTLS:          d.IsMTLS,
			AssetID:         d.AssetID,
			OrgID:           d.OrgID,
			TenantUUID:      d.TenantUUID,
			PrincipalURI:    d.PrincipalURI,
			IPAddress:       d.IPAddress,
			Addresses:       d.Addresses,
			LAN:             d,
		}
		register(merged, d.HostKey(), strings.ToLower(d.DisplayName))
		order = append(order, merged)
	}

	for i := range c.BluetoothDevices {
		d := &c.BluetoothDevices[i]
		if existing := lookup(d.HostKey(), strings.ToLower(d.DisplayName)); existing != nil {
			// Merge BLE into the existing entry.
			existing.Bluetooth = d
			// Index the existing device under the BLE key too so a later
			// transport can still find it by hostname.
			register(existing, d.HostKey())
			// Backfill any fields the existing entry is missing.
			if existing.AgentVersion == "" {
				existing.AgentVersion = d.AgentVersion
			}
			if existing.OS == "" {
				existing.OS = d.OS
			}
			if existing.OSVersion == "" {
				existing.OSVersion = d.OSVersion
			}
			if existing.CPUArchitecture == "" {
				existing.CPUArchitecture = d.CPUArchitecture
			}
			continue
		}
		// BLE-only device.
		merged := &DiscoveredDevice{
			DisplayName:     d.DisplayName,
			AgentVersion:    d.AgentVersion,
			OS:              d.OS,
			OSVersion:       d.OSVersion,
			CPUArchitecture: d.CPUArchitecture,
			Bluetooth:       d,
		}
		register(merged, d.HostKey(), strings.ToLower(d.DisplayName))
		order = append(order, merged)
	}

	// Merge wendy-lite external devices that are one board seen over USB, LAN
	// and BLE. The key is LiteDedupID, compared exactly, not the display name:
	// two boards can share a name.
	// The prefix keeps it from ever matching a LAN or BLE key. A row with no id
	// (an unflashed board) is keyed by its connection so it stands alone.
	for i := range c.ExternalDevices {
		d := &c.ExternalDevices[i]
		if d.ProviderKey != "wendy-lite" {
			continue
		}
		key := "wendy-lite-connection:" + d.ID
		if id := d.LiteDedupID(); id != "" {
			key = "wendy-lite:" + id
		}
		if existing := lookup(key); existing != nil {
			existing.Externals = append(existing.Externals, d)
			sort.Slice(existing.Externals, func(i, j int) bool {
				return existing.Externals[i].Rank() > existing.Externals[j].Rank()
			})
			if existing.CPUArchitecture == "" {
				existing.CPUArchitecture = d.CPUArchitecture
			}
			continue
		}
		merged := &DiscoveredDevice{
			DisplayName:     d.DisplayName,
			CPUArchitecture: d.CPUArchitecture,
			Externals:       []*ExternalDevice{d},
		}
		register(merged, key)
		order = append(order, merged)
	}

	// Mesh never matches an unsigned display name, hostname, or bare UUID.
	for i := range c.MeshDevices {
		mesh := &c.MeshDevices[i]
		principal := CanonicalDevicePrincipal(mesh.Principal)
		if principal == "" {
			continue
		}
		var existing *DiscoveredDevice
		for _, d := range order {
			if CanonicalDevicePrincipal(d.PrincipalURI) == principal {
				existing = d
				break
			}
			for _, ext := range d.Externals {
				if ext.ConnectionInfo["tenantId"] == mesh.Tenant && ext.LiteDedupID() == mesh.Device {
					existing = d
					break
				}
			}
			if existing != nil {
				break
			}
		}
		if existing == nil {
			existing = &DiscoveredDevice{DisplayName: mesh.Name, PrincipalURI: principal, TenantUUID: mesh.Tenant}
			if existing.DisplayName == "" {
				existing.DisplayName = mesh.Device
			}
			order = append(order, existing)
		}
		existing.Mesh = mesh
		existing.Caps = append([]string(nil), mesh.Caps...)
		existing.Sensorlink = slices.Contains(mesh.Caps, "sensors")
		if existing.LAN == nil {
			existing.WendyLite = mesh.Platform == "Lite"
			existing.IsMTLS = mesh.Transport == "mtls-v1"
		}
	}
	result := make([]DiscoveredDevice, 0, len(order))
	for _, d := range order {
		result = append(result, *d)
	}
	return result
}

// IsEmpty returns true if no devices were found across any interface.
func (c *DevicesCollection) IsEmpty() bool {
	return len(c.MeshDevices) == 0 && len(c.USBDevices) == 0 &&
		len(c.LANDevices) == 0 &&
		len(c.BluetoothDevices) == 0 &&
		len(c.EthernetInterfaces) == 0 &&
		len(c.ExternalDevices) == 0 &&
		len(c.Simulators) == 0
}

// ToJSON returns a pretty-printed JSON representation of the collection.
func (c *DevicesCollection) ToJSON() (string, error) {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling devices to JSON: %w", err)
	}
	return string(data), nil
}

// ToHumanReadable returns a human-readable summary of all discovered devices.
func (c *DevicesCollection) ToHumanReadable() string {
	if c.IsEmpty() {
		return "No devices found."
	}

	var sb strings.Builder

	for _, d := range c.USBDevices {
		sb.WriteString("\n" + d.HumanReadable())
	}
	for _, d := range c.EthernetInterfaces {
		sb.WriteString("\n" + d.HumanReadable())
	}
	for _, d := range c.LANDevices {
		sb.WriteString("\n" + d.HumanReadable())
	}
	for _, d := range c.BluetoothDevices {
		sb.WriteString("\n" + d.HumanReadable())
	}
	for _, d := range c.ExternalDevices {
		sb.WriteString("\n" + d.HumanReadable())
	}

	return sb.String()
}
