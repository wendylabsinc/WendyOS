package optimize_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/optimize"
)

func TestOptimizedDockerfileIsInMemory(t *testing.T) {
	dir := t.TempDir()
	original := "FROM python:3.11-slim\nRUN apt-get update && apt-get install -y curl\nRUN pip install -r requirements.txt\n"
	path := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := optimize.LoadConfig(dir)
	if _, ok := optimize.OptimizedDockerfile(dir, "Dockerfile.prod", cfg); ok {
		t.Fatal("rewrote a different target")
	}
	fixed, ok := optimize.OptimizedDockerfile(dir, "Dockerfile", cfg)
	if !ok || !strings.Contains(string(fixed), "--mount=type=cache") || strings.Contains(string(fixed), "--no-install-recommends") {
		t.Fatalf("unexpected automatic edits: %s", fixed)
	}
	if contents, err := os.ReadFile(path); err != nil || string(contents) != original {
		t.Fatalf("changed source: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected generated files: %v, %v", entries, err)
	}
}
