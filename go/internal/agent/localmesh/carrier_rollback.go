package localmesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
)

// LegacyCarrierSnapshot records only the settings understood by a rollback agent.
// Missing object fields carry their zero value in the legacy format.
type LegacyCarrierSnapshot struct {
	Settings map[string]any `json:"settings,omitempty"`
	Disabled bool           `json:"disabled,omitempty"`
}

var legacyCarrierFields = [...]string{"listen", "peers", "tls_listen", "ethernet", "infrastructureWifi", "ble", "nan"}

func legacyCarrierSnapshot(data []byte) (*LegacyCarrierSnapshot, error) {
	if data == nil {
		return &LegacyCarrierSnapshot{Disabled: true}, nil
	}
	// Normalize omitted and explicit zero values before comparing snapshots.
	var config *struct {
		Listen             string    `json:"listen,omitempty"`
		Peers              []TCPPeer `json:"peers,omitempty"`
		TLSListen          string    `json:"tls_listen,omitempty"`
		Ethernet           bool      `json:"ethernet,omitempty"`
		InfrastructureWiFi bool      `json:"infrastructureWifi,omitempty"`
		BLE                bool      `json:"ble,omitempty"`
		NAN                bool      `json:"nan,omitempty"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, errors.New("legacy carrier configuration must be an object")
	}
	canonical, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	snapshot := new(LegacyCarrierSnapshot)
	err = json.Unmarshal(canonical, &snapshot.Settings)
	return snapshot, err
}

// CaptureLegacyBaseline is called before committing v2 settings. A fresh v2
// installation does not need migration metadata.
func (c *TCPConfig) CaptureLegacyBaseline(path string) error {
	if filepath.Base(path) != CarrierConfigName {
		return nil
	}
	c.FormatVersion = 2
	data, err := readCarrierOverride(filepath.Join(filepath.Dir(path), "local-mesh.json"))
	if errors.Is(err, os.ErrNotExist) {
		c.LegacyBaseline = nil
		return nil
	}
	if err != nil {
		return err
	}
	c.LegacyBaseline, err = legacyCarrierSnapshot(data)
	return err
}

func reconcileLegacyCarriers(data, legacy []byte) ([]byte, error) {
	// An unversioned v2 all-off marker predates rollback tracking. There is
	// no baseline to distinguish an old listener from a rollback edit.
	if data == nil {
		return nil, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("wendy net config must be an object")
	}
	// Older development builds saved a v2 file without recording whether a
	// legacy file existed. Keep their explicit settings until the next save
	// captures a baseline. New direct-to-v2 installs record the format only.
	if doc["legacyBaseline"] == nil && doc["formatVersion"] == nil {
		return data, nil
	}
	current, err := legacyCarrierSnapshot(legacy)
	if err != nil {
		return nil, fmt.Errorf("reading legacy carrier settings: %w", err)
	}
	// Before a first legacy file exists a rollback agent uses these defaults.
	previous := LegacyCarrierSnapshot{Settings: map[string]any{"ethernet": true, "infrastructureWifi": true, "ble": true, "nan": true}}
	if raw, ok := doc["legacyBaseline"]; ok {
		previous = LegacyCarrierSnapshot{}
		if err = json.Unmarshal(raw, &previous); err != nil {
			return nil, err
		}
	}
	if previous.Disabled == current.Disabled && maps.EqualFunc(previous.Settings, current.Settings, reflect.DeepEqual) {
		return data, nil
	}
	for _, key := range legacyCarrierFields {
		value := current.Settings[key]
		if !current.Disabled && reflect.DeepEqual(value, previous.Settings[key]) {
			continue
		}
		if value == nil {
			delete(doc, key)
			continue
		}
		doc[key], err = json.Marshal(value)
		if err != nil {
			return nil, err
		}
	}
	if current.Disabled {
		delete(doc, "liteUSB")
	}
	doc["legacyBaseline"], err = json.Marshal(current)
	if err != nil {
		return nil, err
	}
	return json.Marshal(doc)
}
