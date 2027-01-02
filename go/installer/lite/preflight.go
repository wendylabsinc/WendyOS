// Package lite checks installation prerequisites before enrollment or flashing.
package lite

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var ErrCannotEnroll = errors.New("this Wendy Lite build cannot enroll in Wendy Cloud; choose a build with PKI, Cloud and Wi-Fi enabled or install with --pre-enroll=false")

// DefaultsDisableEnrollment checks the configurator's explicit choices.
// Omitted options inherit Kconfig defaults. Check the compiled settings when
// enrollment was requested, since dependencies can affect the effective values.
func DefaultsDisableEnrollment(defaults []string) bool {
	for _, key := range []string{"CONFIG_WENDY_PKI", "CONFIG_WENDY_CLOUD", "CONFIG_WENDY_WIFI_ENABLED"} {
		for _, line := range slices.Backward(defaults) {
			if line == key+"=n" || line == "# "+key+" is not set" {
				return true
			}
			if strings.HasPrefix(line, key+"=") {
				break
			}
		}
	}
	return false
}

// CheckBuildEnrollment mirrors the capability reported by Wendy Lite firmware.
// ESP-IDF writes the effective Kconfig values after applying all defaults.
func CheckBuildEnrollment(buildDir string) error {
	data, err := os.ReadFile(filepath.Join(buildDir, "config", "sdkconfig.json"))
	if err != nil {
		return fmt.Errorf("reading built firmware enrollment capabilities: %w", err)
	}
	var options struct {
		PKI   bool `json:"WENDY_PKI"`
		Cloud bool `json:"WENDY_CLOUD"`
		WiFi  bool `json:"WENDY_WIFI_ENABLED"`
	}
	if err := json.Unmarshal(data, &options); err != nil {
		return fmt.Errorf("reading built firmware enrollment capabilities: %w", err)
	}
	if !options.PKI || !options.Cloud || !options.WiFi {
		return ErrCannotEnroll
	}
	return nil
}

// CheckCompanionHost refuses a build with an ESP-NOW companion on goos
// when build.sh cannot run there: it is a bash script.
func CheckCompanionHost(goos string, companionIDF string) error {
	if companionIDF == "" || goos == "darwin" || goos == "linux" {
		return nil
	}
	return errors.New("the ESP-NOW companion firmware of this board can be built only on macOS and Linux for now")
}
