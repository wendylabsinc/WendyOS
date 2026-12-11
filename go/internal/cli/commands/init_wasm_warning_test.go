package commands

import (
	"errors"
	"os"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const initWASMWarningText = "WebAssembly support is experimental."
const initWASMRecommendation = "Start new applications as regular native ESP-IDF projects."

func TestInitBlankWASMWarning(t *testing.T) {
	for _, tc := range []struct {
		name, target, flag, result string
		choices                    []string
		interactive, approve       bool
		warnings, prompts          int
	}{
		{name: "headless default", target: targetWendyLite, result: langSwift, warnings: 1},
		{name: "interactive swift", target: targetWendyLite, choices: []string{langSwift}, interactive: true, approve: true, result: langSwift, warnings: 1, prompts: 1},
		{name: "decline and choose C", target: targetWendyLite, choices: []string{langSwift, langC}, interactive: true, result: langC, warnings: 1, prompts: 1},
		{name: "decline explicit swift", target: targetWendyLite, flag: langSwift, interactive: true, warnings: 1, prompts: 1},
		{name: "native C", target: targetWendyLite, flag: langC, interactive: true, result: langC},
		{name: "macOS Swift", target: targetDarwin, flag: langSwift, interactive: true, result: langSwift},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			originalTerminal, originalPicker, originalConfirm := isInteractiveTerminalFn, pickInitRows, confirmInitWASM
			t.Cleanup(func() {
				isInteractiveTerminalFn, pickInitRows, confirmInitWASM = originalTerminal, originalPicker, originalConfirm
			})
			isInteractiveTerminalFn = func() bool { return tc.interactive }
			choices := tc.choices
			pickInitRows = func(title string, _ []tui.PickerItem, _ []tui.PickerColumn) (string, error) {
				if title != "What language will you use?" || len(choices) == 0 {
					t.Fatalf("unexpected picker: %s", title)
				}
				if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
					t.Fatalf("before language selection, directory = %v, %v; want empty", entries, err)
				}
				choice := choices[0]
				choices = choices[1:]
				return choice, nil
			}
			prompts := 0
			confirmInitWASM = func(_ string, _ ...tea.ProgramOption) (bool, error) {
				prompts++
				if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
					t.Fatalf("before confirmation, directory = %v, %v; want empty", entries, err)
				}
				return tc.approve, nil
			}
			args := []string{"--target", tc.target, "--app-id", "wasm-warning-test", "--assistant", "skip"}
			if tc.flag != "" {
				args = append(args, "--language", tc.flag)
			}
			cmd := newInitCmd()
			cmd.SetArgs(args)
			var initErr error
			var stderr string
			stdout := captureStdout(t, func() {
				stderr = captureStderr(t, func() { initErr = cmd.Execute() })
			})
			if strings.Contains(stdout, initWASMWarningText) || strings.Contains(stdout, initWASMRecommendation) || strings.Count(stderr, initWASMWarningText) != tc.warnings || strings.Count(stderr, initWASMRecommendation) != tc.warnings || prompts != tc.prompts || len(choices) != 0 {
				t.Fatalf("stdout = %q, stderr = %q, prompts = %d, remaining choices = %v", stdout, stderr, prompts, choices)
			}
			if tc.result == "" {
				if !errors.Is(initErr, ErrUserCancelled) {
					t.Fatalf("init error = %v, want cancellation", initErr)
				}
				if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
					t.Fatalf("after cancellation, directory = %v, %v; want empty", entries, err)
				}
				return
			}
			if initErr != nil {
				t.Fatal(initErr)
			}
			cfg, err := appconfig.LoadFromFile("wendy.json")
			if err != nil || cfg.Language != tc.result {
				t.Fatalf("generated manifest = %+v, error = %v; want language %q", cfg, err, tc.result)
			}
		})
	}
}

func TestInitTemplateWASMWarning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		picker bool
	}{
		{name: "headless named template"},
		{name: "already acknowledged in picker", picker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := chdirTemp(t)
			installInitTemplateArchiveFixtureForTarget(t, appconfig.PlatformWendyLite, targetWendyLite)
			originalPicker, originalConfirm := pickInitRows, confirmInitWASM
			t.Cleanup(func() { pickInitRows, confirmInitWASM = originalPicker, originalConfirm })
			prompts := 0
			confirmInitWASM = func(_ string, _ ...tea.ProgramOption) (bool, error) { prompts++; return true, nil }
			var initErr error
			var stderr string
			stdout := captureStdout(t, func() {
				stderr = captureStderr(t, func() {
					if !tc.picker {
						cmd := newInitCmd()
						cmd.SetArgs([]string{"--here", "--app-id", "wasm-warning-test", "--template", "simple-api", "--git-init", "no"})
						initErr = cmd.Execute()
						return
					}
					meta, err := fetchRepoMetaWithUI("")
					if err != nil {
						initErr = err
						return
					}
					pickInitRows = func(string, []tui.PickerItem, []tui.PickerColumn) (string, error) { return "simple-api", nil }
					opts := initOptions{gitInit: "no", gitInitSet: true}
					group := initProjectGroups(meta, targetWendyLite, true)[0]
					// Exercise interactive selection without a terminal-dependent archive progress bar.
					isInteractiveTerminalFn = func() bool { return true }
					name, err := pickInitProjectFromGroup(meta, group, &opts, true)
					isInteractiveTerminalFn = func() bool { return false }
					if err != nil {
						initErr = err
						return
					}
					initErr = runTemplateFlow(cwd, cwd, "wasm-warning-test", name, targetWendyLite, meta, opts)
				})
			})
			if initErr != nil {
				t.Fatal(initErr)
			}
			if strings.Contains(stdout, initWASMWarningText) || strings.Contains(stdout, initWASMRecommendation) || strings.Count(stderr, initWASMWarningText) != 1 || strings.Count(stderr, initWASMRecommendation) != 1 || (prompts == 1) != tc.picker {
				t.Fatalf("stdout = %q, stderr = %q, prompts = %d", stdout, stderr, prompts)
			}
			if _, err := os.Stat("Package.swift"); err != nil {
				t.Fatalf("template failed to scaffold: %v", err)
			}
		})
	}
}
