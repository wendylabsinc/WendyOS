package espidftoolchain

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Activated identifies an ESP-IDF environment already selected by export.sh.
// Build hosts can use it without changing the machine's EIM configuration.
type Activated struct {
	Python string
	idf    string
}

// ActiveEnvironment returns nil when no POSIX activation is present. Keep
// Windows on the EIM path, which also handles its script conventions.
func ActiveEnvironment() *Activated {
	root, env := os.Getenv("IDF_PATH"), os.Getenv("IDF_PYTHON_ENV_PATH")
	if runtime.GOOS == "windows" || !filepath.IsAbs(root) || !filepath.IsAbs(env) {
		return nil
	}
	return &Activated{Python: filepath.Join(env, "bin", "python"), idf: filepath.Join(root, "tools", "idf.py")}
}

// Check refuses to substitute another IDF release for the version selected
// by the firmware configuration.
func (a *Activated) Check(ctx context.Context, want EIMToolchain, _ io.Writer) error {
	output, err := exec.CommandContext(ctx, a.Python, a.idf, "--version").Output()
	if err != nil {
		return fmt.Errorf("checking the active ESP-IDF environment: %w", err)
	}
	version := strings.TrimPrefix(strings.TrimSpace(string(output)), "ESP-IDF ")
	if !SameIDFVersion(version, want.Version) {
		return fmt.Errorf("the active ESP-IDF version is %s. Activate %s or launch outside the ESP-IDF environment to use EIM", version, want.Version)
	}
	return nil
}

// CommandContext uses the activated interpreter directly, without evaluating arguments
// in a shell. The companion script also invokes idf.py by name.
func (a *Activated) CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	switch name {
	case "python":
		name = a.Python
	case "idf.py":
		args = append([]string{a.idf}, args...)
		name = a.Python
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Environ(), "PATH="+strings.Join([]string{filepath.Dir(a.Python), filepath.Dir(a.idf), os.Getenv("PATH")}, string(os.PathListSeparator)))
	return cmd
}
