package commands

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
)

func TestPublishBuildsBareSwiftPackageForRequestedPlatform(t *testing.T) {
	fakeDockerBuildingLayout(t)
	previous := ensureOCIExportBuilderForBuild
	t.Cleanup(func() { ensureOCIExportBuilderForBuild = previous })
	ensureOCIExportBuilderForBuild = func(context.Context, io.Writer) (string, error) { return "fixture", nil }
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Package.swift"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	const swiftly = `#!/bin/sh
set -eu
case "$*" in
	which*) exit 0 ;;
	*"package dump-package") echo '{"products":[],"targets":[{"name":"Hello","type":"executable"}]}' ;;
	*"sdk list") echo "$TEST_SDK" ;;
	*"--show-bin-path") echo "$TEST_BIN" ;;
	*"--product Hello")
		case "$*" in *"build -c release --swift-sdk=$TEST_SDK --scratch-path "*) ;; *) exit 2 ;; esac
		mkdir -p "$TEST_BIN/Hello_Hello.resources"
		echo hello > "$TEST_BIN/Hello"
		echo resource > "$TEST_BIN/Hello_Hello.resources/fixture"
		echo lib > "$TEST_BIN/libHello.so"
		echo private > "$TEST_BIN/intermediate.o"
		;;
	*) exit 3 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "swiftly"), []byte(swiftly), 0o755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Setenv("TEST_SDK", swifttoolchain.DefaultVersion+"-RELEASE_wendyos_x86_64")
	t.Setenv("TEST_BIN", filepath.Join(work, "swift-build", "release"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	p := publishArgs{platform: "linux/amd64", layoutDir: filepath.Join(work, "oci")}
	if err := buildPublishImage(cmd, dir, work, &appconfig.AppConfig{}, p); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"app": "hello", "Hello_Hello.resources/fixture": "resource", "libHello.so": "lib"} {
		got, err := os.ReadFile(filepath.Join(work, "swift-image", "payload", file))
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Fatalf("%s = %q, %v", file, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "swift-image", "payload", "intermediate.o")); !os.IsNotExist(err) {
		t.Fatalf("unexpected intermediate: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.layoutDir, "index.json")); err != nil {
		t.Fatal(err)
	}
}
