package providers

import (
	"os"
	"path/filepath"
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
