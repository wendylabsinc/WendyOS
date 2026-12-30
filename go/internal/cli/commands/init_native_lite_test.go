package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestInitCommand_NativeWendyLite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "native-app")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cmd := newInitCmd()
	cmd.SetArgs([]string{"--target", "wendy-lite", "--language", "c"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cfg, err := appconfig.LoadFromFile("wendy.json")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppID != "native-app" || cfg.Platform != appconfig.PlatformWendyLite || cfg.Language != "c" || len(cfg.Entitlements) != 0 {
		t.Fatalf("unexpected native project manifest: %+v", cfg)
	}
	if kind, err := resolveRunProjectType(dir, ""); err != nil || kind != "esp-idf" {
		t.Fatalf("run project type = %q, %v; want esp-idf", kind, err)
	}
	if name := espidftoolchain.ProjectName(dir); name != cfg.AppID {
		t.Fatalf("ESP-IDF project name = %q; want %q", name, cfg.AppID)
	}
	source, err := os.ReadFile("main/main.c")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "void app_main(void)\n{\n    ESP_ERROR_CHECK(wendy_core_init());") {
		t.Fatalf("expected app_main to initialize Wendy Core first:\n%s", source)
	}
	if setup, err := espidftoolchain.PrepareSdkconfigDefaultsList(dir); err != nil || setup != nil {
		t.Fatalf("SDKCONFIG_DEFAULTS already prepared: setup = %v, error = %v", setup, err)
	}
	if _, err := os.Stat("sdkconfig.defaults.wendy"); !os.IsNotExist(err) {
		t.Fatalf("device defaults should be generated at run time, got %v", err)
	}
	setup, unchecked, err := espidftoolchain.PrepareWendyCoreVersion(dir, "1.2.3")
	if err != nil || setup == nil || setup.Current != "" || setup.Version != "v1.2.3" || unchecked != "" {
		t.Fatalf("prepare first-run dependency pin: setup = %v, unchecked = %q, error = %v", setup, unchecked, err)
	}
	if err := setup.Apply(); err != nil {
		t.Fatal(err)
	}
	if setup, unchecked, err := espidftoolchain.PrepareWendyCoreVersion(dir, "1.2.3"); err != nil || setup != nil || unchecked != "" {
		t.Fatalf("verify pinned dependency: setup = %v, unchecked = %q, error = %v", setup, unchecked, err)
	}
}

func TestInitCommand_NativeWendyLiteRejectsConflicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		file string
		want string
	}{
		{name: "existing CMake project", file: "CMakeLists.txt", want: "already exists"},
		{name: "existing Swift project", file: "Package.swift", want: "existing swift project"},
		{name: "existing manifest", file: "wendy.json", want: "already exists"},
		{name: "container entitlement", args: []string{"--entitlement", "network"}, want: "container entitlements"},
		{name: "unsupported language", args: []string{"--language", "python"}, want: "valid: c, swift"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if tc.file != "" {
				if err := os.WriteFile(tc.file, []byte("original\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := newInitCmd()
			cmd.SetArgs(append([]string{"--app-id", "native-app", "--target", "wendy-lite", "--language", "c"}, tc.args...))
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("init error = %v; want %q", err, tc.want)
			}
			entries, err := os.ReadDir(".")
			if err != nil {
				t.Fatal(err)
			}
			if tc.file == "" {
				if len(entries) != 0 {
					t.Fatalf("init left files behind: %v", entries)
				}
				return
			}
			if len(entries) != 1 || entries[0].Name() != tc.file {
				t.Fatalf("init changed the directory: %v", entries)
			}
			data, err := os.ReadFile(tc.file)
			if err != nil || string(data) != "original\n" {
				t.Fatalf("init changed %s: content = %q, error = %v", tc.file, data, err)
			}
		})
	}
}
