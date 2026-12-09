package meshsharing

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func SaveNANSchedule(path string, schedule localmesh.NANSchedule) error {
	if err := schedule.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(schedule)
	if err != nil {
		return err
	}
	return atomicConfigFile(localmesh.NANSchedulePath(path), append(data, '\n'))
}

// ApplyRollbackEdits checkpoints the effective settings once at startup, before
// the admin service accepts writes. A second rollback then compares against
// this upgrade even if nobody changes a v2 setting in the meantime.
func ApplyRollbackEdits(path string, self meshid.Device) error {
	saved, err := localmesh.ReadTCPConfigFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// A first upgrade has no v2 state to reconcile.
		if _, err = localmesh.ReadTCPConfigFile(localmesh.DisabledCarrierConfigPath(path)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	next, err := localmesh.ReadCarrierSettings(path)
	if err != nil || bytes.Equal(saved, next) {
		return err
	}
	if len(next) > 65536 {
		return errors.New("reconciled carrier settings exceed the config size limit")
	}
	if _, err = localmesh.ParseTCPConfig(next, self); err != nil {
		return err
	}
	return atomicConfigFile(path, next)
}

// SaveCarrierConfig persists carrier choices independently of participation.
// An explicit all-off override prevents the defaults from taking effect.
func SaveCarrierConfig(path string, self meshid.Device, config localmesh.TCPConfig) error {
	if err := config.CaptureLegacyBaseline(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if config.LegacyBaseline == nil && !config.HasCarrier() && len(config.Peers) == 0 && len(config.Limits) == 0 {
		// Persist the override before changing the active config. The active
		// file always wins, so an interrupted write preserves the old state.
		if err := atomicConfigFile(localmesh.DisabledCarrierConfigPath(path), []byte("disabled\n")); err != nil {
			return err
		}
		if filepath.Base(path) != localmesh.CarrierConfigName {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return syncConfigDir(dir)
		}
		// Keep the versioned document even for all-off. It distinguishes an
		// absent legacy baseline from an old, unversioned all-off marker.
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	config.NANSchedule = nil
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	// Validate the file with the runtime loader before replacing the active document.
	check, err := os.CreateTemp(dir, ".local-mesh-check-*")
	if err != nil {
		return err
	}
	defer os.Remove(check.Name())
	if _, err = check.Write(data); err != nil {
		check.Close()
		return err
	}
	if err = check.Close(); err != nil {
		return err
	}
	if _, err = localmesh.LoadTCPConfig(check.Name(), self); err != nil {
		return err
	}
	return atomicConfigFile(path, append(data, '\n'))
}
