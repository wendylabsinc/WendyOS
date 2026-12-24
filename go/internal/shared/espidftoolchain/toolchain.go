package espidftoolchain

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/version"
)

// DefaultVersion is the ESP-IDF version used to build Wendy Lite native apps
// when the device gives no Wendy Lite version (see ProjectToolchain.UseIDF),
// named as eim (the ESP-IDF Installation Manager) names it.
const DefaultVersion = "v6.0.3"

// EIMFormula is Espressif's Homebrew formula for eim, which has macOS and Linux
// builds. It is tap-qualified so a formula of the same name in another tap
// cannot stand in for it.
const EIMFormula = "espressif/eim/eim"

// ErrEIMNotInstalled reports that eim is not on PATH, so EnsureEIMToolchain cannot
// check or install the toolchain. The CLI offers to install eim when it sees it.
var ErrEIMNotInstalled = errors.New("eim (ESP-IDF Installation Manager) is not installed")

var execCommandContext = exec.CommandContext

// IsEspIdfProject reports whether dir contains an ESP-IDF project.
//
// A directory is considered an ESP-IDF project when it contains an sdkconfig
// (or sdkconfig.defaults) file, or a top-level CMakeLists.txt that includes
// the IDF build system entry point (project.cmake resolved via IDF_PATH or
// an esp-idf directory). A plain CMakeLists.txt without such an include is
// not enough, so generic CMake projects are not misclassified.
func IsEspIdfProject(dir string) bool {
	for _, name := range []string{"sdkconfig", "sdkconfig.defaults"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	content, err := os.ReadFile(filepath.Join(dir, "CMakeLists.txt"))
	if err != nil {
		return false
	}
	if !bytes.Contains(content, []byte("project.cmake")) {
		return false
	}
	// Require the include path to reference an IDF install, e.g.
	// include($ENV{IDF_PATH}/tools/cmake/project.cmake) or a path
	// containing an esp-idf directory.
	return bytes.Contains(content, []byte("IDF_PATH")) ||
		bytes.Contains(content, []byte("esp-idf"))
}

// projectNamePattern matches a CMake project() command and captures its first
// argument, the project name. CMake command names are case-insensitive.
var projectNamePattern = regexp.MustCompile(`(?i)^\s*project\s*\(\s*([A-Za-z0-9._-]+)`)

// ProjectName extracts the project name from the top-level CMakeLists.txt in
// dir, i.e. the first argument of the project(...) command. It returns "" if
// the file is missing or contains no project() declaration.
func ProjectName(dir string) string {
	f, err := os.Open(filepath.Join(dir, "CMakeLists.txt"))
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		if m := projectNamePattern.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

// ProjectTarget returns the IDF target (SoC name, e.g. "esp32c6") the project
// in dir has been configured for, read from the IDF_TARGET property of
// build/config/sdkconfig.json. It returns "" if the project has not been
// configured yet (file missing, unparseable, or no IDF_TARGET property).
func ProjectTarget(dir string) string {
	content, err := os.ReadFile(filepath.Join(dir, "build", "config", "sdkconfig.json"))
	if err != nil {
		return ""
	}
	var config struct {
		IdfTarget string `json:"IDF_TARGET"`
	}
	if err := json.Unmarshal(content, &config); err != nil {
		return ""
	}
	return config.IdfTarget
}

// BuildIDFVersion returns the ESP-IDF version that configured the build
// folder of the project in dir: the git_revision of
// build/project_description.json, such as "v6.0.3". It returns "" when the
// project has not been configured.
func BuildIDFVersion(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "build", "project_description.json"))
	if err != nil {
		return ""
	}
	var description struct {
		GitRevision string `json:"git_revision"`
	}
	if json.Unmarshal(data, &description) != nil {
		return ""
	}
	return description.GitRevision
}

// SameIDFVersion reports whether the ESP-IDF version that configured a
// build folder (BuildIDFVersion) is want, an eim name such as "v6.1". A
// development suffix ("v6.1-dirty") counts as the same version.
func SameIDFVersion(configured, want string) bool {
	return configured == want || strings.HasPrefix(configured, want+"-")
}

// CachedBuildPython reads the interpreter path that ESP-IDF saved in the CMake
// cache. An existing cache without a PYTHON value returns an empty string.
func CachedBuildPython(dir string) (string, error) {
	cache, err := os.ReadFile(filepath.Join(dir, "build", "CMakeCache.txt"))
	if err != nil {
		return "", fmt.Errorf("reading ESP-IDF build configuration: %w", err)
	}
	for line := range strings.Lines(string(cache)) {
		key, python, found := strings.Cut(strings.TrimRight(line, "\r\n"), "=")
		name, _, _ := strings.Cut(key, ":")
		if found && name == "PYTHON" && python != "" {
			return python, nil
		}
	}
	return "", nil
}

// EIMBuildPythonChanged compares the cached interpreter path with the active
// one. Different paths to the same executable can invalidate the cache.
func EIMBuildPythonChanged(ctx context.Context, version, cachedPython string) (bool, error) {
	if cachedPython == "" {
		return false, nil
	}
	activePython, err := EIMPythonPath(ctx, version)
	if err != nil {
		return false, err
	}
	return cachedPython != activePython, nil
}

// ReadSdkconfig reads the sdkconfig of the ESP-IDF project in dir and returns
// the value of each requested setting, typed: a boolean option comes back as a
// bool, an integer one as an int, and a string one with its quotes stripped.
//
// A setting that is not set is left out of the result rather than reported, so
// a lookup of it yields nil, which stays distinct from an option genuinely set
// to an empty string (CONFIG_WENDY_WIFI_SSID="" is a real one). Only a failure
// to read the file is an error.
//
// This reads the sdkconfig idf.py generates in the project directory, which
// exists only once the project has been configured — not sdkconfig.defaults,
// which merely seeds it. Its lines look like:
//
//	CONFIG_ESP_CONSOLE_UART_DEFAULT=y
//	# CONFIG_ESP_CONSOLE_USB_SERIAL_JTAG is not set
//	CONFIG_ESP_CONSOLE_UART_BAUDRATE=115200
//	CONFIG_IDF_TARGET="esp32c6"
func ReadSdkconfig(dir string, keys []string) (map[string]any, error) {
	f, err := os.Open(filepath.Join(dir, "sdkconfig"))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[key] = struct{}{}
	}

	values := make(map[string]any, len(keys))
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skipping every comment is what detects an unset option: Kconfig
		// writes those as "# CONFIG_X is not set" rather than leaving them
		// out, and either way the option never enters the map.
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		// The generated file never pads the assignment, but a hand-edited one
		// can, and a padded key would otherwise read as unset.
		key = strings.TrimSpace(key)
		if _, ok := wanted[key]; !ok {
			continue
		}
		// Last one wins, as Kconfig itself resolves it. IDF appends a
		// deprecated-alias section naming retired options
		// (CONFIG_CONSOLE_UART_DEFAULT for CONFIG_ESP_CONSOLE_UART_DEFAULT),
		// but never the same option twice, so this only matters for a
		// hand-edited file.
		values[key] = parseSdkconfigValue(strings.TrimSpace(value))
	}
	// Without this a truncated read would look like a project with every
	// option unset, i.e. a misconfiguration rather than a failure to read.
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// parseSdkconfigValue converts the right-hand side of an sdkconfig assignment
// to the Go type the option holds:
//
//	y      -> true
//	n      -> false
//	"text" -> "text"
//	115200 -> 115200
//	0x8000 -> 32768
//
// An unrecognized form is returned as its raw string, so an option this does
// not know how to type stays visible to the caller instead of vanishing.
func parseSdkconfigValue(value string) any {
	switch value {
	case "y":
		return true
	case "n":
		// The generated sdkconfig writes "# CONFIG_X is not set" instead, but
		// a sdkconfig.defaults does use =n.
		return false
	}
	// A matched pair only: strings.Trim(value, `"`), the idiom used elsewhere
	// in the repo, would also eat an unbalanced quote belonging to the value.
	if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
		return value[1 : len(value)-1]
	}
	// Base 0 so hex values (CONFIG_PARTITION_TABLE_OFFSET=0x8000) parse too.
	// int rather than int64, so an untyped constant in a caller's comparison
	// — which boxes into any as an int — actually matches.
	if n, err := strconv.ParseInt(value, 0, strconv.IntSize); err == nil {
		return int(n)
	}
	return value
}

const minimumEIMVersion = "0.19.0"

// CheckEIM requires a stable EIM release at or above the minimum version.
// A missing executable returns an error wrapping ErrEIMNotInstalled.
func CheckEIM(ctx context.Context) error {
	_, err := checkEIMVersion(ctx)
	return err
}

func checkEIMVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	out, err := execCommandContext(ctx, "eim", "--version").Output()
	if errors.Is(err, exec.ErrNotFound) {
		return "", fmt.Errorf("%w. EIM %s or newer is required. %s", ErrEIMNotInstalled, minimumEIMVersion, eimInstallHint(runtime.GOOS))
	}
	if err != nil {
		return "", fmt.Errorf("running 'eim --version': %w", err)
	}
	installed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "eim "))
	number := strings.TrimPrefix(installed, "v")
	baseVersion := strings.SplitN(number, "+", 2)[0]
	if !stableVersion.MatchString(number) || version.CompareVersions(baseVersion, minimumEIMVersion) < 0 {
		return "", fmt.Errorf("EIM %q does not meet the minimum supported stable version %s. %s", installed, minimumEIMVersion, eimUpgradeHint(runtime.GOOS))
	}
	return baseVersion, nil
}

func eimUpgradeHint(goos string) string {
	const releases = "https://github.com/espressif/idf-im-ui/releases"
	if goos == "windows" {
		return "Upgrade with 'winget upgrade --id Espressif.EIM-CLI --exact' or install a newer release from " + releases
	}
	return "Upgrade with 'brew update && brew upgrade " + EIMFormula + "' if installed with Homebrew, or install a newer release from " + releases
}

// EIMVersion returns the eim name of an ESP-IDF version: the ESP-IDF tag,
// "v6.0.3" for "6.0.3" and "v6.1" for "6.1". A name that already starts with
// "v" is returned as is.
func EIMVersion(idfVersion string) string {
	if strings.HasPrefix(idfVersion, "v") {
		return idfVersion
	}
	return "v" + idfVersion
}

// eimInstallHint names the package-manager command that installs eim on goos.
func eimInstallHint(goos string) string {
	if goos == "windows" {
		return "install it via 'winget install --id Espressif.EIM-CLI --exact --source winget' or see https://dl.espressif.com/dl/eim/"
	}
	return "install it via 'brew install " + EIMFormula + "' or see https://dl.espressif.com/dl/eim/"
}

// IdfCommandContext returns a command that runs idf.py with the given
// arguments inside the DefaultVersion ESP-IDF environment. 'eim run' performs
// the activation (including the toolchain's Python venv) itself, runs the
// command in the caller's working directory and propagates its exit code.
// eim takes the command as a single string and interprets it with a POSIX
// shell, so each argument is quoted to survive spaces and other shell
// metacharacters.
func IdfCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return EIMCommandContext(ctx, DefaultVersion, "idf.py", args...)
}

// EIMCommandContext returns a command that runs name with the given arguments
// inside the environment of the ESP-IDF version (an eim name such as "v6.1"),
// with 'eim run', in the caller's working directory. Each argument is quoted
// for the POSIX shell that eim runs the command with.
func EIMCommandContext(ctx context.Context, version, name string, args ...string) *exec.Cmd {
	return execCommandContext(ctx, "eim", "run", shellCommand(name, args), version)
}

// EIMScriptCommandContext is EIMCommandContext for a script that runs idf.py
// itself. eim's activation defines idf.py as a shell alias, which the script
// does not get, so the command puts the ESP-IDF tools folder, which holds
// idf.py, first on PATH, as ESP-IDF's export.sh does.
func EIMScriptCommandContext(ctx context.Context, version, name string, args ...string) *exec.Cmd {
	return execCommandContext(ctx, "eim", "run", `PATH="$IDF_PATH/tools:$PATH" `+shellCommand(name, args), version)
}

// shellCommand returns name and args as a POSIX shell command, each word
// quoted with shellQuote.
func shellCommand(name string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuote(name))
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

// shellSafePattern matches arguments that need no quoting in a POSIX shell.
var shellSafePattern = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// shellQuote returns arg quoted for a POSIX shell, leaving it untouched when
// it contains only safe characters so typical commands stay readable in logs.
func shellQuote(arg string) string {
	if shellSafePattern.MatchString(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
}
