package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/espidftoolchain"
)

func TestSimulatorUARTConfigPreservesAppSettings(t *testing.T) {
	input := []byte("CONFIG_APP_TARGET=42\n# CONFIG_WENDY_USJ_USE_UART is not set\nCONFIG_ESP_CONSOLE_USB_SERIAL_JTAG=y\nCONFIG_ESP_CONSOLE_SECONDARY_USB_SERIAL_JTAG=y\n# CONFIG_ESP_CONSOLE_SECONDARY_NONE is not set\n")
	result := simulatorUARTConfig(input)
	if strings.Contains(string(result), "USB_SERIAL_JTAG") || strings.Count(string(result), "CONFIG_WENDY_USJ_USE_UART") != 1 {
		t.Fatalf("conflicting console modes in %q", result)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sdkconfig"), result, 0600); err != nil {
		t.Fatal(err)
	}
	keys := []string{"CONFIG_APP_TARGET", "CONFIG_ESP_CONSOLE_UART_DEFAULT", "CONFIG_WENDY_USJ_USE_UART"}
	cfg, err := espidftoolchain.ReadSdkconfig(dir, keys)
	if err != nil || cfg[keys[1]] != true || cfg[keys[2]] != true || !strings.Contains(string(result), "CONFIG_APP_TARGET=42") {
		t.Fatalf("config %v: %v", cfg, err)
	}
}

func TestPrepareSimulatorUARTRegeneratesStaleConfig(t *testing.T) {
	dir := t.TempDir()
	const target = "esp32s3"
	const original = "CONFIG_IDF_TARGET=\"esp32s3\"\nCONFIG_WENDY_USJ_USE_UART=y\nCONFIG_APP_SETTING=42\n"
	configPath := filepath.Join(dir, "sdkconfig")
	if err := os.WriteFile(configPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	root, args, err := prepareSimulatorUART(dir, target, target, false)
	if err != nil {
		t.Fatal(err)
	}
	if root != dir || len(args) != 0 {
		t.Fatalf("expected to reuse the current UART build, got %q with arguments %v", root, args)
	}

	root, args, err = prepareSimulatorUART(dir, target, target, true)
	if err != nil {
		t.Fatal(err)
	}
	const simDir = ".wendy-build/sim-uart"
	if root != filepath.Join(dir, simDir) || !slices.Contains(args, "SDKCONFIG="+simDir+"/sdkconfig") {
		t.Fatalf("expected an isolated simulator config, got %q with arguments %v", root, args)
	}
	config, err := espidftoolchain.ReadSdkconfig(root, []string{"CONFIG_WENDY_USJ_USE_UART", "CONFIG_APP_SETTING"})
	if err != nil {
		t.Fatal(err)
	}
	if _, stale := config["CONFIG_APP_SETTING"]; stale || config["CONFIG_WENDY_USJ_USE_UART"] != true {
		t.Fatalf("expected UART enabled and stale app setting omitted, got %v", config)
	}
	hardware, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(hardware) != original {
		t.Fatalf("project sdkconfig changed to %q", hardware)
	}
}
