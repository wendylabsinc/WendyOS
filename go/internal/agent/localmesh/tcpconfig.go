package localmesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const CarrierConfigName = "local-mesh-v2.json"

// TCPConfig retains explicit TCP simulation links and independently enables
// discovered wendy net carriers. Each explicit edge is configured at both ends.
type TCPConfig struct {
	FormatVersion  uint32                 `json:"formatVersion,omitempty" cbor:"-"`
	LegacyBaseline *LegacyCarrierSnapshot `json:"legacyBaseline,omitempty" cbor:"-"`
	Limits         CarrierLimits          `json:"limits,omitempty" cbor:"L,omitempty"`
	Listen         string                 `json:"listen" cbor:"l"`
	Peers          []TCPPeer              `json:"peers" cbor:"p"`
	NAN            bool                   `json:"nan,omitempty" cbor:"n,omitempty"`
	BLE            bool                   `json:"ble,omitempty" cbor:"b,omitempty"`
	LiteUSB        *bool                  `json:"liteUSB,omitempty" cbor:"u,omitempty"`
	// NANSchedule is supplied by the separate, optional settings file.
	NANSchedule *NANSchedule `json:"nanSchedule,omitempty" cbor:"-"`
	// TLSListen enables native TLS packet attachments without per-device configuration.
	TLSListen string `json:"tls_listen,omitempty" cbor:"e,omitempty"`
	// WiFiProvisioningReview opts in to a capability hint without enabling any carrier.
	WiFiProvisioningReview bool `json:"wifiProvisioningReview,omitempty" cbor:"-"`

	// devices holds the parsed peer identities, in the same order as Peers.
	devices            []meshid.Device
	Ethernet           bool `json:"ethernet,omitempty" cbor:"E,omitempty"`
	InfrastructureWiFi bool `json:"infrastructureWifi,omitempty" cbor:"i,omitempty"`
}

// TCPPeer names a configured neighbour by its device UUID - the same 16 bytes
// the mesh address and link-local ordering are derived from. There is no asset
// number and no organization number: the tenant comes from this device's own
// verified certificate.
type TCPPeer struct {
	Device  string `json:"device" cbor:"d"`
	Address string `json:"address" cbor:"a"`
}

type TCPIdentity struct {
	// TimePolicy is runtime-only and applies solely to mesh carrier credentials.
	TimePolicy              *certs.CertificateTimePolicy `json:"-" cbor:"-"`
	NameSource              func() string                `json:"-"`
	Name                    string
	AgentPort               uint16
	RegistryPort            uint16        // local ingress only, never advertised
	AppEndpoints            []AppEndpoint // supplied only for ready local listeners
	Certificate, Chain, Key string
	Agent                   *AgentMetadata
	// PreparedCredentials carries the provisioning snapshot shared with the
	// app sessions. Configured carriers should use the same verified CA set.
	PreparedCredentials *Credentials `json:"-"`
}

func (id TCPIdentity) MeshCredentials() (*Credentials, error) {
	if id.PreparedCredentials != nil {
		return id.PreparedCredentials, nil
	}
	if id.TimePolicy != nil {
		return NewCredentialsWithTimePolicy(id.Certificate, id.Chain, id.Key, *id.TimePolicy)
	}
	return NewCredentials(id.Certificate, id.Chain, id.Key)
}

// LiteUSBEnabled reports the saved choice. Existing carrier documents that
// omit Lite USB keep discovery off.
func (c *TCPConfig) LiteUSBEnabled() bool {
	return c != nil && c.LiteUSB != nil && *c.LiteUSB
}

// HasCarrier reports whether any configured provider should run.
func (c *TCPConfig) HasCarrier() bool {
	return c != nil && (c.Listen != "" || c.TLSListen != "" || c.Ethernet || c.InfrastructureWiFi || c.BLE || c.NAN || c.LiteUSBEnabled())
}

// Devices returns the parsed peers of a config loaded for self.
func (c *TCPConfig) Devices() []meshid.Device { return c.devices }

// ReadTCPConfigFile reads a bounded snapshot using the configuration loader's
// opener. On Linux this also rejects symlinks and special or unprotected files,
// so watchers cannot block on FIFOs or bypass the privileged loader's checks.
func ReadTCPConfigFile(path string) ([]byte, error) {
	f, err := openTCPConfig(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 65536 {
		return nil, errors.New("wendy net config size out of range")
	}
	return data, nil
}

// DisabledCarrierConfigPath returns the path of the all-carriers-off marker.
func DisabledCarrierConfigPath(path string) string { return path + ".disabled" }

// ReadTCPConfigSnapshot returns the effective carrier document. A nil
// snapshot means the administrator explicitly disabled all carriers.
func ReadTCPConfigSnapshot(path string) ([]byte, error) {
	data, err := ReadCarrierSettings(path)
	if err != nil || data == nil {
		return data, err
	}
	schedule := LoadNANSchedule(path)
	if schedule == nil {
		return data, nil
	}
	var settings map[string]json.RawMessage
	if err = json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("reading Wendy Net carrier settings: %w", err)
	}
	if settings == nil {
		return nil, errors.New("Wendy Net carrier settings must be an object")
	}
	settings["nanSchedule"], err = json.Marshal(schedule)
	if err != nil {
		return nil, err
	}
	return json.Marshal(settings)
}

// ReadCarrierSettings reconciles the saved documents without overlaying the NAN schedule.
func ReadCarrierSettings(path string) ([]byte, error) {
	// Read the new settings (including an all-off marker) first. A rollback
	// can still read both legacy files exactly as the old Agent left them.
	data, err := readCarrierOverride(path)
	if filepath.Base(path) == CarrierConfigName && (err == nil || errors.Is(err, os.ErrNotExist)) {
		legacy, legacyErr := readCarrierOverride(filepath.Join(filepath.Dir(path), "local-mesh.json"))
		if errors.Is(err, os.ErrNotExist) {
			data, err = legacy, legacyErr
		} else if legacyErr == nil {
			return reconcileLegacyCarriers(data, legacy)
		} else if !errors.Is(legacyErr, os.ErrNotExist) {
			warnLegacyCarriers(legacyErr)
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		data, err = json.Marshal(TCPConfig{FormatVersion: 2, Ethernet: true, InfrastructureWiFi: true, BLE: true, NAN: true, LiteUSB: new(true)})
		return append(data, '\n'), err
	}
	return data, err
}

func readCarrierOverride(path string) ([]byte, error) {
	data, err := ReadTCPConfigFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		return data, err
	}
	override, err := ReadTCPConfigFile(DisabledCarrierConfigPath(path))
	if err != nil {
		return nil, err
	}
	if string(override) != "disabled\n" {
		return nil, errors.New("invalid Wendy Net carrier disable override")
	}
	return nil, nil
}

func LoadTCPConfig(path string, self meshid.Device) (*TCPConfig, error) {
	data, err := ReadTCPConfigSnapshot(path)
	if err != nil {
		return nil, err
	}
	return ParseTCPConfig(data, self)
}

// DecodeTCPConfig reads the carrier policy before a local identity is available.
func DecodeTCPConfig(data []byte) (*TCPConfig, error) {
	if data == nil {
		return nil, nil
	}
	// The disk format accepts leaf-only fields. They do not enable a carrier
	// and are omitted when settings are saved.
	var stored *struct {
		TCPConfig
		LeafListen   json.RawMessage `json:"leafListen"`
		LeafBLEPeers json.RawMessage `json:"leafBLEPeers"`
		LeafTimeURL  json.RawMessage `json:"leafTimeURL"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("wendy net config: %w", err)
	}
	if stored == nil {
		return nil, errors.New("wendy net config must be an object")
	}
	cfg := stored.TCPConfig
	if err := cfg.Limits.Validate(); err != nil {
		return nil, err
	}
	if cfg.NANSchedule != nil {
		if err := cfg.NANSchedule.Validate(); err != nil {
			return nil, err
		}
	}
	retired := len(stored.LeafListen) != 0 || len(stored.LeafBLEPeers) != 0 || len(stored.LeafTimeURL) != 0
	hasCarrier := cfg.NAN || cfg.BLE || cfg.Ethernet || cfg.InfrastructureWiFi || cfg.TLSListen != ""
	if retired && !hasCarrier && cfg.LiteUSB == nil && cfg.Listen == "" && len(cfg.Peers) == 0 {
		return nil, nil
	}
	if err := cfg.validateListeners(); err != nil {
		return nil, err
	}
	if len(cfg.Peers) > 64 {
		return nil, errors.New("too many configured wendy net peers")
	}
	return &cfg, nil
}

// ParseTCPConfig validates an effective snapshot and resolves its configured peer identities.
func ParseTCPConfig(data []byte, self meshid.Device) (*TCPConfig, error) {
	cfg, err := DecodeTCPConfig(data)
	if err != nil {
		return nil, err
	}
	if err := cfg.ResolvePeers(self); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ResolvePeers binds the configured TCP peer identifiers to the enrolled tenant.
func (cfg *TCPConfig) ResolvePeers(self meshid.Device) error {
	if cfg == nil {
		return nil
	}
	seen := make(map[string]bool, len(cfg.Peers))
	devices := make([]meshid.Device, 0, len(cfg.Peers))
	for _, p := range cfg.Peers {
		device, err := meshid.ParseDevice(self.Tenant(), p.Device)
		if err != nil {
			return fmt.Errorf("wendy net peer: %w", err)
		}
		if device.Principal() == self.Principal() || seen[device.Principal()] {
			return fmt.Errorf("invalid or duplicate wendy net peer device %s", p.Device)
		}
		seen[device.Principal()] = true
		if err := validateTCPAddress(p.Address, false); err != nil {
			return fmt.Errorf("peer %s: %w", p.Device, err)
		}
		devices = append(devices, device)
	}
	cfg.devices = devices
	return nil
}

// validateListeners checks the rules that combine listeners, peers and LAN
// carriers. They need no device identity.
func (c *TCPConfig) validateListeners() error {
	if c.Listen == "" {
		if len(c.Peers) != 0 {
			return errors.New("listen is required for configured TCP peers; enable a carrier for discovery-only networking")
		}
	} else if err := validateTCPAddress(c.Listen, true); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if c.TLSListen != "" {
		if err := validateTCPAddress(c.TLSListen, true); err != nil {
			return fmt.Errorf("tls_listen: %w", err)
		}
		if c.TLSListen == c.Listen {
			return errors.New("tls_listen must use a separate listener")
		}
		host, port, _ := net.SplitHostPort(c.TLSListen)
		ip := net.ParseIP(host)
		portNumber, _ := strconv.Atoi(port)
		if (c.Ethernet || c.InfrastructureWiFi) && portNumber == TLSLANPort &&
			(host == "" || (ip != nil && ip.IsUnspecified())) {
			return errors.New("tls_listen wildcard port 43024 conflicts with automatic LAN listeners; use another port or disable LAN discovery")
		}
	}
	return nil
}

func validateTCPAddress(address string, listen bool) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("port must be 1..65535")
	}
	if !listen && (host == "" || host == "0.0.0.0" || host == "::") {
		return errors.New("peer needs a concrete host")
	}
	return nil
}
