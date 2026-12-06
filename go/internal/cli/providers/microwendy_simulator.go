package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/espidftoolchain"
)

// A native app reboots the device into the uploaded image. Its WendyCom
// driver must therefore own UART0 again after installation.
func configureSimulatorUART(ctx context.Context, projectPath, target, configuredTarget string, toolchain *espidftoolchain.ProjectToolchain) (string, []string, error) {
	current, err := espidftoolchain.ReadSdkconfig(projectPath, []string{"CONFIG_WENDY_USJ_USE_UART", "CONFIG_IDF_TARGET"})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	if target == configuredTarget && current["CONFIG_WENDY_USJ_USE_UART"] == true {
		return projectPath, nil, nil
	}
	// Keep the hardware build and sdkconfig available for a subsequent hardware run.
	// Relative IDF arguments work both on the host and in its container toolchain.
	const root = ".wendy-build/sim-uart"
	buildRoot := filepath.Join(projectPath, root)
	if err := os.MkdirAll(buildRoot, 0o755); err != nil {
		return "", nil, err
	}
	var seed []byte
	if current["CONFIG_IDF_TARGET"] == target {
		seed, err = os.ReadFile(filepath.Join(projectPath, "sdkconfig"))
		if err != nil {
			return "", nil, err
		}
	}
	// ESP-IDF applies the project's normal sdkconfig.defaults to settings
	// absent from the seed, including on the first build of a new project.
	if err := os.WriteFile(filepath.Join(buildRoot, "sdkconfig"), simulatorUARTConfig(seed), 0o600); err != nil {
		return "", nil, err
	}
	args := []string{"-B", root + "/build", "-D", "SDKCONFIG=" + root + "/sdkconfig", "-D", "IDF_TARGET=" + target}
	if err := toolchain.Run(ctx, projectPath, append(args, "reconfigure")...); err != nil {
		return "", nil, fmt.Errorf("configure app for simulator UART0: %w", err)
	}
	return buildRoot, args, nil
}

func simulatorUARTConfig(seed []byte) []byte {
	// Remove conflicting members of IDF's primary/secondary console choice
	// (including deprecated aliases). Retain unrelated project settings.
	var result strings.Builder
	for line := range strings.SplitSeq(string(seed), "\n") {
		key, _, _ := strings.Cut(strings.TrimPrefix(line, "# "), "=")
		key = strings.TrimSuffix(key, " is not set")
		if strings.HasPrefix(key, "CONFIG_ESP_CONSOLE_") || strings.HasPrefix(key, "CONFIG_CONSOLE_UART") ||
			key == "CONFIG_WENDY_USJ" || key == "CONFIG_WENDY_USJ_USE_UART" {
			continue
		}
		result.WriteString(line)
		result.WriteByte('\n')
	}
	result.WriteString("CONFIG_ESP_CONSOLE_UART_DEFAULT=y\nCONFIG_ESP_CONSOLE_SECONDARY_NONE=y\nCONFIG_WENDY_USJ=y\nCONFIG_WENDY_USJ_USE_UART=y\n")
	return []byte(result.String())
}
