// Package litecompanion builds and updates the ESP-Hosted radio firmware
// paired with a Wendy Lite ESP32-P4 host.
package litecompanion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
)

// Image pairs the radio firmware with the build ID reported after reboot.
type Image struct {
	BuildID string
	Data    []byte
}

type Builder func(ctx context.Context, out io.Writer, dir, eimVersion, staging string) error

func buildRadio(ctx context.Context, out io.Writer, dir, eimVersion, staging string) error {
	toolchain := espidftoolchain.EIMToolchain{Version: eimVersion, Target: "esp32c6"}
	if err := espidftoolchain.EnsureEIMToolchain(ctx, toolchain, out); err != nil {
		return err
	}
	cmd := espidftoolchain.EIMScriptCommandContext(ctx, eimVersion, Script, Source, staging)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", Script, err)
	}
	return nil
}

// Where Build works, in the build folder of a wendy-lite commit.
const (
	Folder             = "espnow-companion"
	Staging            = "staging"       // build.sh's staging folder, kept for debugging
	liteCompanionImage = "companion.bin" // the image, kept for the next build
	BuildID            = "companion.id"  // its build ID, written last
	// Script builds the companion; its source is the
	// ESP-Hosted component that the main build fetched.
	Script = "tools/espnow-companion/build.sh"
	Source = "managed_components/espressif__esp_hosted"
)

// Build returns the ESP-NOW companion firmware of the wendy-lite
// checkout in dir: the firmware of the board's radio chip, which
// Install sends through the host after flashing it. It builds it
// with tools/espnow-companion/build.sh in ESP-IDF eimVersion, after the main
// build, which fetches its ESP-Hosted sources. The companion depends only on
// the commit, so a build stays in the build folder, outside build/, and the
// next build of the commit reuses it.
//
// build.sh does not choose an ESP-IDF version: it refuses to run unless the
// active one is the version it names, which espnow_companion_idf must match.
func Build(ctx context.Context, out io.Writer, dir, eimVersion string, run Builder) (*Image, error) {
	if run == nil {
		run = buildRadio
	}
	if out == nil {
		out = io.Discard
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	folder := filepath.Join(dir, Folder)
	if companion, err := readLiteCompanion(folder); err == nil {
		fmt.Fprintf(out, "\nReusing the ESP-NOW companion firmware %s of the build folder.\n", companion.BuildID)
		return companion, nil
	}

	// build.sh refuses a staging folder that an earlier build made.
	if err := os.RemoveAll(folder); err != nil {
		return nil, fmt.Errorf("removing the ESP-NOW companion folder: %w", err)
	}
	staging := filepath.Join(Folder, Staging)
	if err := run(ctx, out, dir, eimVersion, staging); err != nil {
		return nil, err
	}

	built := filepath.Join(dir, staging, "slave", "build")
	// The version of the image, which the companion reports.
	buildID, err := readLiteCompanionVersion(filepath.Join(built, "config", "sdkconfig.json"))
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(built, "network_adapter.bin"))
	if err != nil {
		return nil, fmt.Errorf("reading the ESP-NOW companion firmware: %w", err)
	}
	if err := os.WriteFile(filepath.Join(folder, liteCompanionImage), data, 0o644); err != nil {
		return nil, err
	}
	// Last: the ID marks a complete build.
	if err := os.WriteFile(filepath.Join(folder, BuildID), []byte(buildID+"\n"), 0o644); err != nil {
		return nil, err
	}
	return &Image{BuildID: buildID, Data: data}, nil
}

// readLiteCompanion returns the companion that an earlier build kept in
// folder, and an error when there is none.
func readLiteCompanion(folder string) (*Image, error) {
	id, err := os.ReadFile(filepath.Join(folder, BuildID))
	if err != nil {
		return nil, err
	}
	buildID := strings.TrimSpace(string(id))
	if buildID == "" {
		return nil, fmt.Errorf("%s is empty", BuildID)
	}
	data, err := os.ReadFile(filepath.Join(folder, liteCompanionImage))
	if err != nil {
		return nil, err
	}
	return &Image{BuildID: buildID, Data: data}, nil
}

// readLiteCompanionVersion returns APP_PROJECT_VER of the sdkconfig.json of
// the companion build: build.sh sets it to the build ID.
func readLiteCompanionVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the ESP-NOW companion configuration: %w", err)
	}
	var sdkconfig struct {
		Version string `json:"APP_PROJECT_VER"`
	}
	if err := json.Unmarshal(data, &sdkconfig); err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	if sdkconfig.Version == "" {
		return "", fmt.Errorf("%s has no APP_PROJECT_VER", path)
	}
	return sdkconfig.Version, nil
}
