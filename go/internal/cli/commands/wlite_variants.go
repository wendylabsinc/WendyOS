package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/osimage"
)

// wendyLiteCatalogJSON is copied verbatim from wendy-lite/catalog.json.
// To update the variant list, paste the current file content between the
// backticks — nothing else to touch.
const wendyLiteCatalogJSON = `
{
    "version": 2,
    "binaries": [
        {
            "name": "esp32c5_net_psram",
            "target": "esp32c5",
            "board_cfg": "esp32c5_net_psram",
            "flash_size": "8MB"
        },
        {
            "name": "esp32c6_net",
            "target": "esp32c6",
            "board_cfg": "esp32c6_net",
            "flash_size": "8MB"
        },
        {
            "name": "esp32c5_native",
            "target": "esp32c5",
            "board_cfg": "esp32c5_generic_native",
            "flash_size": "4MB"
        },
        {
            "name": "esp32c6_native",
            "target": "esp32c6",
            "board_cfg": "esp32c6_generic_native",
            "flash_size": "4MB"
        },
        {
            "name": "esp32c61_native",
            "target": "esp32c61",
            "board_cfg": "esp32c61_generic_native",
            "flash_size": "4MB"
        },
        {
            "name": "esp32s3_native",
            "target": "esp32s3",
            "board_cfg": "esp32s3_generic_native",
            "flash_size": "4MB"
        },
        {
            "name": "esp32s31_native",
            "target": "esp32s31",
            "board_cfg": "esp32s31_generic_native",
            "flash_size": "4MB",
            "idf_version": "v6.1",
            "preview": true
        },
        {
            "name": "esp32s31_korvo_1_native",
            "target": "esp32s31",
            "board_cfg": "esp32s31_korvo_1_native",
            "flash_size": "16MB",
            "idf_version": "v6.1",
            "preview": true
        },
        {
            "name": "esp32s3_seeed_xiao_native",
            "target": "esp32s3",
            "board_cfg": "seeed_xiao_esp32s3_native",
            "flash_size": "8MB"
        },
        {
            "name": "esp32s3_m5_stamp_s3_native",
            "target": "esp32s3",
            "board_cfg": "m5_stamp_s3_native",
            "flash_size": "8MB"
        },
        {
            "name": "esp32p4_dfr1172_firebeetle_native",
            "target": "esp32p4",
            "board_cfg": "dfr1172_firebeetle_native",
            "flash_size": "16MB"
        },
        {
            "name": "esp32s31_mosaico_native",
            "target": "esp32s31",
            "board_cfg": "esp32s31_mosaico_native",
            "flash_size": "16MB",
            "idf_image": "espressif/idf@sha256:30b42a38415e918b1b14825ccf0e4c40e7910c5132618dcd12e3c45361be0943",
            "preview": true,
            "project_dir": "samples/mosaico_dashboard"
        }
    ],
    "targets": [
        {
            "name": "esp32c5",
            "display_name": "ESP32-C5"
        },
        {
            "name": "esp32c6",
            "display_name": "ESP32-C6"
        },
        {
            "name": "esp32c61",
            "display_name": "ESP32-C61"
        },
        {
            "name": "esp32p4",
            "display_name": "ESP32-P4"
        },
        {
            "name": "esp32s3",
            "display_name": "ESP32-S3"
        },
        {
            "name": "esp32s31",
            "display_name": "ESP32-S31 (preview)"
        }
    ],
    "boards": [
        {
            "name": "esp32c5_net_psram",
            "display_name": "ESP32-C5, 8MB flash + 8MiB PSRAM, Wendy Net router + WASM",
            "binary": "esp32c5_net_psram",
            "target": "esp32c5",
            "cloud_enrollment": true
        },
        {
            "name": "esp32c6_net",
            "display_name": "ESP32-C6, 8MB flash, single-carrier Wendy Net + small WASM guest",
            "binary": "esp32c6_net",
            "target": "esp32c6",
            "cloud_enrollment": false
        },
        {
            "name": "esp32c5_generic_native",
            "display_name": "Generic ESP32-C5 board, 4MB flash",
            "binary": "esp32c5_native",
            "target": "esp32c5",
            "cloud_enrollment": true
        },
        {
            "name": "esp32c6_generic_native",
            "display_name": "Generic ESP32-C6 board, 4MB flash",
            "binary": "esp32c6_native",
            "target": "esp32c6",
            "cloud_enrollment": true
        },
        {
            "name": "esp32c61_generic_native",
            "display_name": "Generic ESP32-C61 board, 4MB flash",
            "binary": "esp32c61_native",
            "target": "esp32c61",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s3_generic_native",
            "display_name": "Generic ESP32-S3 board, 4MB flash",
            "binary": "esp32s3_native",
            "target": "esp32s3",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s31_generic_native",
            "display_name": "Generic ESP32-S31 board, 4MB flash, preview",
            "binary": "esp32s31_native",
            "target": "esp32s31",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s31_korvo_1_native",
            "display_name": "ESP32-S31-Korvo-1 V1.1, 16MB flash, 16MB PSRAM, camera/microphone SensorLink, preview",
            "binary": "esp32s31_korvo_1_native",
            "target": "esp32s31",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s3_seeed_xiao_native",
            "display_name": "Seeed Studio XIAO ESP32S3, 8MB flash, 8MB PSRAM, Sense camera/mic SensorLink",
            "binary": "esp32s3_seeed_xiao_native",
            "target": "esp32s3",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s3_m5_stamp_s3_native",
            "display_name": "M5Stack StampS3, 8MB flash",
            "binary": "esp32s3_m5_stamp_s3_native",
            "target": "esp32s3",
            "cloud_enrollment": true
        },
        {
            "name": "esp32p4_dfr1172_firebeetle_native",
            "display_name": "DFRobot FireBeetle 2 ESP32-P4 (DFR1172), 16MB flash, 32MB PSRAM",
            "binary": "esp32p4_dfr1172_firebeetle_native",
            "target": "esp32p4",
            "cloud_enrollment": true
        },
        {
            "name": "esp32s31_mosaico_native",
            "display_name": "ESP-Mosaico, 16MB flash, touch display, mesh dashboard, preview",
            "binary": "esp32s31_mosaico_native",
            "target": "esp32s31",
            "cloud_enrollment": true
        }
    ]
}
`

// wendyLiteCloudImage names the ESP32-C6 image the after-flash messages point
// users at; those messages do not know the board.
const wendyLiteCloudImage = "Generic ESP32-C6 board, 4MB flash"

// WendyLiteBoard is one installable Wendy Lite flavor: a board paired with
// the firmware binary built for it and the ESP32 target chip it runs on.
type WendyLiteBoard struct {
	Board       string
	Target      string
	DisplayName string
	Version     string
	// CloudEnrollment is the catalog's cloud_enrollment value for the image;
	// nil when the catalog says nothing (an older catalog).
	CloudEnrollment *bool
}

// wendyLiteCatalogBoard is one entry of the embedded catalog's boards array.
type wendyLiteCatalogBoard struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Binary      string `json:"binary"`
	Target      string `json:"target"`
	// CloudEnrollment is nil when the catalog has no cloud_enrollment field.
	CloudEnrollment *bool `json:"cloud_enrollment,omitempty"`
}

// wendyLiteCatalogBoards parses the embedded catalog and returns its boards
// in catalog order.
func wendyLiteCatalogBoards() ([]wendyLiteCatalogBoard, error) {
	var catalog struct {
		Boards []wendyLiteCatalogBoard `json:"boards"`
	}
	if err := json.Unmarshal([]byte(wendyLiteCatalogJSON), &catalog); err != nil {
		return nil, fmt.Errorf("parsing embedded Wendy Lite catalog: %w", err)
	}
	return catalog.Boards, nil
}

// WendyLiteBoards returns the Wendy Lite boards from the embedded catalog, in
// catalog order. The catalog carries no version information yet, so Version
// is always "(latest)".
func WendyLiteBoards() ([]WendyLiteBoard, error) {
	catalogBoards, err := wendyLiteCatalogBoards()
	if err != nil {
		return nil, err
	}

	boards := make([]WendyLiteBoard, 0, len(catalogBoards))
	for _, b := range catalogBoards {
		boards = append(boards, WendyLiteBoard{
			Board:       b.Name,
			Target:      b.Target,
			DisplayName: b.DisplayName,
			Version:     "(latest)",

			CloudEnrollment: b.CloudEnrollment,
		})
	}
	return boards, nil
}

// WendyLiteTarget is one ESP32 chip family the Wendy Lite catalog builds
// firmware for (e.g. "esp32c6").
type WendyLiteTarget struct {
	Name        string
	DisplayName string
}

// wendyLiteCatalogTarget is one entry of the embedded catalog's targets array.
type wendyLiteCatalogTarget struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
}

// wendyLiteCatalogTargets parses the embedded catalog and returns its targets
// in catalog order.
func wendyLiteCatalogTargets() ([]wendyLiteCatalogTarget, error) {
	var catalog struct {
		Targets []wendyLiteCatalogTarget `json:"targets"`
	}
	if err := json.Unmarshal([]byte(wendyLiteCatalogJSON), &catalog); err != nil {
		return nil, fmt.Errorf("parsing embedded Wendy Lite catalog: %w", err)
	}
	return catalog.Targets, nil
}

// WendyLiteTargets returns the ESP32 chip targets from the embedded catalog,
// in catalog order.
func WendyLiteTargets() ([]WendyLiteTarget, error) {
	catalogTargets, err := wendyLiteCatalogTargets()
	if err != nil {
		return nil, err
	}

	targets := make([]WendyLiteTarget, 0, len(catalogTargets))
	for _, t := range catalogTargets {
		targets = append(targets, WendyLiteTarget{
			Name:        t.Name,
			DisplayName: t.DisplayName,
		})
	}
	return targets, nil
}

// WendyLiteFirmwareID returns the firmware ID for a catalog board: its binary
// name without the "wendy_mcu_" prefix. Firmware IDs are the keys the GCS
// firmware manifests are published under.
func WendyLiteFirmwareID(board string) (string, error) {
	boards, err := wendyLiteCatalogBoards()
	if err != nil {
		return "", err
	}
	for _, b := range boards {
		if b.Name == board {
			return strings.TrimPrefix(b.Binary, "wendy_mcu_"), nil
		}
	}
	return "", fmt.Errorf("board %q not found in the Wendy Lite catalog", board)
}

// WendyLiteTargetForBoard returns the ESP32 target associated with a catalog
// board. Keeping this lookup in the catalog layer ensures firmware selection
// and the pre-flash chip-model check are derived from the same board record.
func WendyLiteTargetForBoard(board string) (string, error) {
	boards, err := wendyLiteCatalogBoards()
	if err != nil {
		return "", err
	}
	for _, b := range boards {
		if b.Name == board {
			return b.Target, nil
		}
	}
	return "", fmt.Errorf("board %q not found in the Wendy Lite catalog", board)
}

// wendyLiteBoardsWithFirmware filters boards down to those with a published
// firmware version in the main manifest's Firmware map, keyed by firmware ID.
// nightly selects which channel must have a build, matching how Linux
// devices are filtered in runOSInstall: nightly falls back to the stable
// version when no nightly build is published.
func wendyLiteBoardsWithFirmware(boards []WendyLiteBoard, firmware map[string]manifestDevice, nightly bool) []WendyLiteBoard {
	available := make([]WendyLiteBoard, 0, len(boards))
	for _, b := range boards {
		firmwareID, err := WendyLiteFirmwareID(b.Board)
		if err != nil {
			continue
		}
		chip, ok := firmware[firmwareID]
		if !ok || chip.ManifestPath == "" {
			continue
		}
		version := chip.Latest
		if nightly && chip.LatestNightly != "" {
			version = chip.LatestNightly
		}
		if version == "" {
			continue
		}
		available = append(available, b)
	}
	return available
}

// WendyLiteBoardsWithFirmware returns the catalog boards that currently have
// published firmware, so pickers never offer a board whose flash attempt
// would fail immediately after selection. The firmware list is in the master
// manifest, which a ctx from osimage.WithCatalogCache does not download twice.
func WendyLiteBoardsWithFirmware(ctx context.Context, nightly bool) ([]WendyLiteBoard, error) {
	boards, err := WendyLiteBoards()
	if err != nil {
		return nil, err
	}
	main, err := osimage.FetchCatalog(ctx)
	if err != nil {
		return nil, err
	}
	return wendyLiteBoardsWithFirmware(boards, main.Firmware, nightly), nil
}
