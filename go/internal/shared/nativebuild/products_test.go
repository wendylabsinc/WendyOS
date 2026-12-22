package nativebuild

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestLooksLikeCLTOnlySelected(t *testing.T) {
	cltOutput := `xcodebuild: error: unable to find utility "xcodebuild", not a developer tool or in PATH
xcode-select: error: tool 'xcodebuild' requires Xcode, but active developer directory '/Library/Developer/CommandLineTools' is a command line tools instance`
	if !looksLikeCLTOnlySelected(cltOutput) {
		t.Error("expected CLT-only output to be detected")
	}
	if looksLikeCLTOnlySelected("xcodebuild: error: Scheme MyScheme is not currently configured") {
		t.Error("did not expect an unrelated xcodebuild error to be detected as CLT-only")
	}
	if looksLikeCLTOnlySelected("") {
		t.Error("did not expect empty output to be detected as CLT-only")
	}
}

// ---------------------------------------------------------------------------
// parseXcodeSchemes
// ---------------------------------------------------------------------------

func TestParseXcodeSchemes_Project(t *testing.T) {
	data := []byte(`{
		"project": {
			"configurations": ["Debug","Release"],
			"name": "HelloXcode",
			"schemes": ["HelloXcode","HelloXcodeTests"],
			"targets": ["HelloXcode"]
		}
	}`)
	schemes, err := parseXcodeSchemes(data)
	if err != nil {
		t.Fatalf("parseXcodeSchemes error: %v", err)
	}
	if len(schemes) != 2 || schemes[0] != "HelloXcode" || schemes[1] != "HelloXcodeTests" {
		t.Errorf("parseXcodeSchemes = %v; want [HelloXcode HelloXcodeTests]", schemes)
	}
}

func TestParseXcodeSchemes_Workspace(t *testing.T) {
	data := []byte(`{
		"workspace": {
			"name": "MyWorkspace",
			"schemes": ["AppScheme"]
		}
	}`)
	schemes, err := parseXcodeSchemes(data)
	if err != nil {
		t.Fatalf("parseXcodeSchemes error: %v", err)
	}
	if len(schemes) != 1 || schemes[0] != "AppScheme" {
		t.Errorf("parseXcodeSchemes = %v; want [AppScheme]", schemes)
	}
}

func TestParseXcodeSchemes_EmptySchemes(t *testing.T) {
	data := []byte(`{"project": {"schemes": []}}`)
	schemes, err := parseXcodeSchemes(data)
	if err != nil {
		t.Fatalf("parseXcodeSchemes error: %v", err)
	}
	if len(schemes) != 0 {
		t.Errorf("parseXcodeSchemes = %v; want empty", schemes)
	}
}

func TestParseXcodeSchemes_NeitherKey(t *testing.T) {
	data := []byte(`{"other": {}}`)
	_, err := parseXcodeSchemes(data)
	if err == nil {
		t.Fatal("parseXcodeSchemes expected error when neither project nor workspace key present")
	}
}

func TestParseXcodeSchemes_InvalidJSON(t *testing.T) {
	_, err := parseXcodeSchemes([]byte("not json"))
	if err == nil {
		t.Fatal("parseXcodeSchemes expected error for invalid JSON")
	}
}

// ---------------------------------------------------------------------------
// findXcodeBuildProduct
// ---------------------------------------------------------------------------

func TestFindXcodeBuildProduct_Binary(t *testing.T) {
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a fake binary.
	if err := os.WriteFile(filepath.Join(releaseDir, "MyCLI"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	path, isApp, err := findXcodeBuildProduct(derived, "MyCLI")
	if err != nil {
		t.Fatalf("findXcodeBuildProduct error: %v", err)
	}
	if isApp {
		t.Error("isApp should be false for plain binary")
	}
	if filepath.Base(path) != "MyCLI" {
		t.Errorf("product path base = %q; want %q", filepath.Base(path), "MyCLI")
	}
}

func TestFindXcodeBuildProduct_AppBundle(t *testing.T) {
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	appDir := filepath.Join(releaseDir, "MyApp.app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a fake binary inside the bundle.
	macosDir := filepath.Join(appDir, "Contents", "MacOS")
	if err := os.MkdirAll(macosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(macosDir, "MyApp"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	path, isApp, err := findXcodeBuildProduct(derived, "MyApp")
	if err != nil {
		t.Fatalf("findXcodeBuildProduct error: %v", err)
	}
	if !isApp {
		t.Error("isApp should be true for .app bundle")
	}
	if filepath.Base(path) != "MyApp.app" {
		t.Errorf("product path base = %q; want %q", filepath.Base(path), "MyApp.app")
	}
}

func TestFindXcodeBuildProduct_AppBundleTakesPrecedenceOverBinary(t *testing.T) {
	// When both a .app dir and a plain binary exist, .app wins.
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	if err := os.MkdirAll(filepath.Join(releaseDir, "MyApp.app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(releaseDir, "MyApp"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, isApp, err := findXcodeBuildProduct(derived, "MyApp")
	if err != nil {
		t.Fatalf("findXcodeBuildProduct error: %v", err)
	}
	if !isApp {
		t.Error("isApp should be true when .app dir present alongside binary")
	}
}

func TestFindXcodeBuildProduct_NotFound(t *testing.T) {
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, _, err := findXcodeBuildProduct(derived, "Ghost")
	if err == nil {
		t.Fatal("findXcodeBuildProduct expected error when product not found, got nil")
	}
}

// ---------------------------------------------------------------------------
// xcodeEntrypoint
// ---------------------------------------------------------------------------

func TestXcodeEntrypoint(t *testing.T) {
	tests := []struct {
		productPath string
		isApp       bool
		want        string
	}{
		{"/path/to/Build/Products/Release/MyCLI", false, "MyCLI"},
		{"/path/to/Build/Products/Release/MyApp.app", true, "MyApp.app/Contents/MacOS/MyApp"},
		{"/path/to/Build/Products/Release/HelloXcode.app", true, "HelloXcode.app/Contents/MacOS/HelloXcode"},
		{"/path/to/Build/Products/Release/Tool", false, "Tool"},
	}
	for _, tt := range tests {
		got := xcodeEntrypoint(tt.productPath, tt.isApp)
		if got != tt.want {
			t.Errorf("xcodeEntrypoint(%q, %v) = %q; want %q", tt.productPath, tt.isApp, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// assembleXcodeSyncEntries
// ---------------------------------------------------------------------------

func TestAssembleXcodeSyncEntries_Binary(t *testing.T) {
	// Build a fake Release directory with a binary and a sibling .bundle.
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(releaseDir, "MyCLI")
	if err := os.WriteFile(binPath, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(releaseDir, "Resources.bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "info.plist"), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	cfg := &appconfig.AppConfig{AppID: "mycli"}

	entries, err := assembleXcodeSyncEntries(binPath, false, cwd, cfg)
	if err != nil {
		t.Fatalf("assembleXcodeSyncEntries error: %v", err)
	}

	// Expect binary + bundle entries.
	remotes := make(map[string]bool)
	for _, e := range entries {
		remotes[e.RemotePath] = true
	}
	if !remotes["MyCLI"] {
		t.Error("expected binary entry with remotePath MyCLI")
	}
	if !remotes["Resources.bundle"] {
		t.Error("expected bundle entry with remotePath Resources.bundle")
	}
}

func TestAssembleXcodeSyncEntries_AppBundle(t *testing.T) {
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	appPath := filepath.Join(releaseDir, "MyApp.app")
	macosDir := filepath.Join(appPath, "Contents", "MacOS")
	if err := os.MkdirAll(macosDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	cfg := &appconfig.AppConfig{AppID: "myapp"}

	entries, err := assembleXcodeSyncEntries(appPath, true, cwd, cfg)
	if err != nil {
		t.Fatalf("assembleXcodeSyncEntries error: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry for .app bundle, got %d", len(entries))
	}
	if entries[0].RemotePath != "MyApp.app" {
		t.Errorf("remotePath = %q; want %q", entries[0].RemotePath, "MyApp.app")
	}
	if entries[0].LocalPath != appPath {
		t.Errorf("localPath = %q; want %q", entries[0].LocalPath, appPath)
	}
}

func TestAssembleXcodeSyncEntries_SandboxAndFiles(t *testing.T) {
	derived := t.TempDir()
	releaseDir := filepath.Join(derived, "Build", "Products", "Release")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(releaseDir, "Tool")
	if err := os.WriteFile(binPath, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	// Create sandbox.sb in the project directory.
	if err := os.WriteFile(filepath.Join(cwd, "sandbox.sb"), []byte("(version 1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a user file.
	if err := os.WriteFile(filepath.Join(cwd, "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create an explicit Brewfile outside the project root.
	if err := os.MkdirAll(filepath.Join(cwd, "ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "ops", "Brewfile"), []byte("brew \"jq\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &appconfig.AppConfig{
		AppID:    "tool",
		Files:    []appconfig.FileSyncEntry{{Path: "config.json"}},
		Brewfile: "ops/Brewfile",
	}

	entries, err := assembleXcodeSyncEntries(binPath, false, cwd, cfg)
	if err != nil {
		t.Fatalf("assembleXcodeSyncEntries error: %v", err)
	}

	remotes := make(map[string]bool)
	for _, e := range entries {
		remotes[e.RemotePath] = true
	}
	if !remotes["sandbox.sb"] {
		t.Error("expected sandbox.sb entry")
	}
	if !remotes["config.json"] {
		t.Error("expected config.json entry from wendy.json Files")
	}
	if !remotes["ops/Brewfile"] {
		t.Error("expected explicit Brewfile entry")
	}
}

func TestAssembleSwiftPMSyncEntries_IncludesSiblingResourceDirectories(t *testing.T) {
	binDir := t.TempDir()
	binaryPath := filepath.Join(binDir, "MySwiftApp")
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("WriteFile binary: %v", err)
	}

	bundleDir := filepath.Join(binDir, "MySwiftApp.bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatalf("MkdirAll bundle: %v", err)
	}

	resourcesDir := filepath.Join(binDir, "MySwiftApp.resources")
	if err := os.MkdirAll(resourcesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll resources: %v", err)
	}

	cwd := t.TempDir()
	cfg := &appconfig.AppConfig{AppID: "sh.wendy.MySwiftApp"}

	entries, err := assembleSwiftPMSyncEntries(binaryPath, cwd, cfg)
	if err != nil {
		t.Fatalf("assembleSwiftPMSyncEntries: %v", err)
	}

	remotes := make(map[string]bool)
	for _, entry := range entries {
		remotes[entry.RemotePath] = true
	}
	if !remotes["MySwiftApp"] {
		t.Fatalf("expected binary entry with remotePath MySwiftApp")
	}
	if !remotes["MySwiftApp.bundle"] {
		t.Fatalf("expected bundle entry with remotePath MySwiftApp.bundle")
	}
	if !remotes["MySwiftApp.resources"] {
		t.Fatalf("expected resources entry with remotePath MySwiftApp.resources")
	}
}
