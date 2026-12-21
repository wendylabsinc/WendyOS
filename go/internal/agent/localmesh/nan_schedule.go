package localmesh

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/time/rate"
)

type NANDataBand struct {
	Enabled bool   `json:"enabled"`
	Channel uint32 `json:"channel"`
	Slots   uint32 `json:"slots"`
}

type NANSchedule struct {
	LowBand  NANDataBand `json:"lowBand"`
	HighBand NANDataBand `json:"highBand"`
}

// Effective returns the saved data schedule or the fleet default.
func (s *NANSchedule) Effective() NANSchedule {
	if s != nil {
		return *s
	}
	return NANSchedule{
		LowBand:  NANDataBand{Enabled: true, Channel: 6, Slots: 3},
		HighBand: NANDataBand{Enabled: true, Channel: 44, Slots: 20},
	}
}

func (s NANSchedule) Validate() error {
	low, high := s.LowBand.Channel, s.HighBand.Channel
	if low < 1 || low > 14 {
		return fmt.Errorf("Wi-Fi Aware 2.4 GHz channel must be between 1 and 14")
	}
	if !((high >= 36 && high <= 64 && high%4 == 0) ||
		(high >= 100 && high <= 144 && high%4 == 0) ||
		(high >= 149 && high <= 177 && (high-149)%4 == 0)) {
		return fmt.Errorf("invalid Wi-Fi Aware 5 GHz channel %d", high)
	}
	if s.LowBand.Slots < 1 || s.LowBand.Slots > 31 || s.HighBand.Slots < 1 || s.HighBand.Slots > 31 {
		return errors.New("Wi-Fi Aware slot counts must be between 1 and 31")
	}
	if s.LowBand.Enabled && s.HighBand.Enabled && s.LowBand.Slots+s.HighBand.Slots > 31 {
		return errors.New("enabled Wi-Fi Aware bands can use at most 31 slots in total")
	}
	return nil
}

// NANSchedulePath keeps the separate settings readable across agent upgrades
// and downgrades. Older agents can still read the strict carrier document.
func NANSchedulePath(carrierConfigPath string) string {
	if filepath.Base(carrierConfigPath) == CarrierConfigName {
		carrierConfigPath = filepath.Join(filepath.Dir(carrierConfigPath), "local-mesh.json")
	}
	return carrierConfigPath + ".nan-schedule"
}

// The carrier supervisor polls this file every two seconds.
var scheduleWarnings = rate.NewLimiter(rate.Every(time.Minute), 1)

// LoadNANSchedule returns nil to select fleet defaults when the optional
// schedule is absent or unreadable. Reading never replaces the saved file.
func LoadNANSchedule(carrierConfigPath string) *NANSchedule {
	schedule, err := ReadNANSchedule(carrierConfigPath)
	if err != nil && scheduleWarnings.Allow() {
		slog.Warn("Using default Wi-Fi Aware schedule", "path", NANSchedulePath(carrierConfigPath), "error", err)
	}
	return schedule
}

func ReadNANSchedule(carrierConfigPath string) (*NANSchedule, error) {
	data, err := ReadTCPConfigFile(NANSchedulePath(carrierConfigPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var settings NANSchedule
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return nil, fmt.Errorf("reading Wi-Fi Aware schedule: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("Wi-Fi Aware schedule has trailing data")
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	return &settings, nil
}
