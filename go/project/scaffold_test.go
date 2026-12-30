package project_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/project"
)

func TestScaffold(t *testing.T) {
	for _, tc := range []struct {
		template     project.Template
		file, marker string
	}{
		{project.Python, "demo_app/__init__.py", "def main()"},
		{project.Docker, "Dockerfile", "FROM ubuntu"},
		{project.Swift, "Package.swift", "WendyLite"},
	} {
		t.Run(string(tc.template), func(t *testing.T) {
			dir := t.TempDir()
			create := func() error { return project.Scaffold(dir, "demo-app", "wendy-lite", tc.template, nil) }
			if err := create(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.file)
			data, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(data), tc.marker) {
				t.Fatal(err, string(data))
			}
			if err := os.WriteFile(path, []byte("local edits"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := create(); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "local edits" {
				t.Fatal("overwrote local changes")
			}
		})
	}
}
func TestScaffoldRejectsInvalidAppID(t *testing.T) {
	if err := project.Scaffold(t.TempDir(), "../outside", "", project.Swift, nil); err == nil {
		t.Fatal("bad app ID accepted")
	}
}
