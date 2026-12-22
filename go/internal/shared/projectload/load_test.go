package projectload_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectload"
)

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	dir := filepath.Join(t.TempDir(), "Camera Test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadCreatesDefaultsOnce(t *testing.T) {
	dir := project(t, map[string]string{"requirements.txt": "flask"})
	req := deploy.Request{ProjectPath: dir, WaitReady: true, Start: true}
	p, err := projectload.Load(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Created || p.Dir != dir || p.Type != "python" || p.Config.AppID != "camera-test" || p.Config.Language != "python" || len(p.Config.Entitlements) != 2 {
		t.Fatalf("unexpected defaults: %+v, %+v", p, p.Config)
	}
	q, err := projectload.Load(t.Context(), req)
	if err != nil || q.Created || q.Config.AppID != p.Config.AppID {
		t.Fatalf("reusing config: %+v, %v", q, err)
	}
}

func TestLoadRejectsInvalidInputBeforeCreatingManifest(t *testing.T) {
	for _, tc := range []struct {
		name, file, buildType, want string
		wait                        bool
	}{
		{"compose", "compose.yaml", "", "Compose projects", true},
		{"host swift", "Package.swift", "", "Swift packages", true},
		{"unknown override", "Dockerfile", "unknown", "invalid value", false},
		{"missing marker", "Dockerfile", "swift", "not available", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := project(t, map[string]string{tc.file: ""})
			req := deploy.Request{ProjectPath: dir, BuildType: tc.buildType, WaitReady: tc.wait, Start: true}
			if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, expected %q", err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "wendy.json")); !os.IsNotExist(err) {
				t.Fatalf("unexpected generated manifest: %v", err)
			}
		})
	}
}

func TestLoadComposeAndRemoteBuildHost(t *testing.T) {
	dir := project(t, map[string]string{"compose.yaml": "services: {}", "Dockerfile": "FROM scratch"})
	req := deploy.Request{ProjectPath: dir, Start: true}
	p, err := projectload.Load(t.Context(), req)
	if err != nil || p.Created || p.Type != "compose" || p.Config != nil {
		t.Fatalf("compose: %+v, %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("WENDY_CONFIG_DIR"), "config.json"), []byte(`{"defaultBuildHost":"  build-agent  "}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), "cannot build Compose") {
		t.Fatalf("remote Compose: %v", err)
	}
	req.BuildType = "docker"
	req.WaitReady = true
	if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), "--build-host") {
		t.Fatalf("remote wait: %v", err)
	}
	req.WaitReady = false
	p, err = projectload.Load(t.Context(), req)
	if err != nil || p.BuildHost != "build-agent" || p.Type != "docker" {
		t.Fatalf("remote Docker: %+v, %v", p, err)
	}
}

func TestLoadAppliesDebugToMemoryOnly(t *testing.T) {
	const manifest = `{"appId":"camera","language":"python","extra":true}`
	dir := project(t, map[string]string{
		"wendy.json":           manifest,
		"build.stagefile.yaml": "stages: [{install: {pip: {requirements: requirements.txt}}}]",
		"requirements.txt":     "flask",
	})
	req := deploy.Request{ProjectPath: dir, Debug: true}
	if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), "debugpy") {
		t.Fatalf("missing debugpy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("debugpy==1.8\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := projectload.Load(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Config.Debug || len(p.Warnings) == 0 || len(p.Config.Entitlements) != 1 || p.Config.Entitlements[0].Mode != "host" {
		t.Fatalf("debug deployment: %+v, %+v", p, p.Config)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "wendy.json")); err != nil || string(data) != manifest {
		t.Fatalf("manifest changed: %s %v", data, err)
	}
}

func TestLoadNativeRoutingAndInvalidConfig(t *testing.T) {
	dir := project(t, map[string]string{"wendy.json": `{"appId":"camera","platform":"darwin","run":{"command":"/usr/bin/true"}}`})
	req := deploy.Request{ProjectPath: dir, Start: true}
	p, err := projectload.Load(t.Context(), req)
	if err != nil || p.Type != "native-process" {
		t.Fatalf("native: %+v %v", p, err)
	}
	req.WaitReady = true
	if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), "native commands") {
		t.Fatalf("native wait: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wendy.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := projectload.Load(t.Context(), req); err == nil || !strings.Contains(err.Error(), "invalid wendy.json") {
		t.Fatalf("invalid manifest: %v", err)
	}
}

func TestLoadRequiresExplicitPathAndHonorsCancellation(t *testing.T) {
	dir := project(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := projectload.Load(ctx, deploy.Request{ProjectPath: dir}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := projectload.Load(t.Context(), deploy.Request{ProjectPath: "  "}); err == nil {
		t.Fatal("empty path permitted")
	}
	if _, err := os.Stat(filepath.Join(dir, "wendy.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file: %v", err)
	}
}

func TestEnsureConfigDeclineAndConcurrentCreate(t *testing.T) {
	path := filepath.Join(project(t, nil), "wendy.json")
	decline := errors.New("defer")
	if _, created, err := projectload.EnsureConfig(path, func(string) error { return decline }); !errors.Is(err, decline) || created {
		t.Fatalf("decline: %v %v", created, err)
	}
	_, created, err := projectload.EnsureConfig(path, func(string) error { return os.WriteFile(path, []byte(`{"appId":"other"}`), 0600) })
	if !errors.Is(err, os.ErrExist) || created {
		t.Fatalf("concurrent create: %v %v", created, err)
	}
	if cfg, err := appconfig.LoadFromFile(path); err != nil || cfg.AppID != "other" {
		t.Fatalf("overwrote concurrent manifest: %+v, %v", cfg, err)
	}
}

func TestLoadConfinesManifestToProject(t *testing.T) {
	dir := project(t, nil)
	other := filepath.Join(t.TempDir(), "wendy.json")
	if err := os.Symlink(other, filepath.Join(dir, "wendy.json")); err != nil {
		t.Skip(err)
	}
	req := deploy.Request{ProjectPath: dir}
	if _, err := projectload.Load(t.Context(), req); err == nil {
		t.Fatal("dangling symlink accepted")
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("created file outside project: %v", err)
	}
	if err := os.WriteFile(other, []byte(`{"appId":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := projectload.Load(t.Context(), req); err == nil {
		t.Fatal("external manifest accepted")
	}
}
