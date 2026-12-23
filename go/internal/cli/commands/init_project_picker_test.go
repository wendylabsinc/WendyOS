package commands

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

func TestInitESP32ProjectRuntimeColumn(t *testing.T) {
	meta := &repoMeta{Templates: []repoMetaTemplate{
		{Name: "blink-rgb-led", Languages: []string{langC}},
		{Name: "blink-led", Languages: []string{langSwift}},
		{Name: "both", Languages: []string{langSwift, langC}},
		{Name: "legacy"},
	}}
	columns := initESP32ProjectColumns(meta)
	if len(columns) != 3 || columns[0].Title != "Name" || columns[1].Title != "Runtime" || columns[2].Title != "Description" {
		t.Fatalf("unexpected columns: %+v", columns)
	}
	for project, want := range map[string]string{
		"blink-rgb-led": "native", "blink-led": "wasm", "both": "native/wasm",
		"legacy": "", "": "native/wasm", initProjectBack: "",
	} {
		if got := columns[1].Value(tui.PickerItem{Value: project}); got != want {
			t.Errorf("runtime for %q = %q, want %q", project, got, want)
		}
	}
	model := tui.NewPickerWithTitleAndColumns("Choose a project for ESP32", columns)
	var view tea.Model = model
	for _, message := range []tea.Msg{
		tea.WindowSizeMsg{Width: 44, Height: 16},
		tui.PickerAddMsg{Items: []tui.PickerItem{
			{Name: "Back to deployment groups", Value: initProjectBack, SortKey: "~1"},
			{Name: "both", Value: "both", Description: "This description does not fit in the narrow terminal"},
		}},
		tui.PickerDoneMsg{},
	} {
		view, _ = view.Update(message)
	}
	if output := view.View(); !strings.Contains(output, "Runtime") || !strings.Contains(output, "native/wasm") {
		t.Fatalf("runtime is hidden in the narrow picker:\n%s", output)
	}
}

func TestPickInitProjectWASMConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, key, project, target, want string
		chooseLanguage, wantLanguage     string
		prompts, picks                   int
		cancelled                        bool
	}{
		{name: "yes", key: "y", project: "swift-app", target: targetWendyLite, want: "swift-app", wantLanguage: langSwift, prompts: 1, picks: 1},
		{name: "enter goes back", key: "\r", project: "swift-app", target: targetWendyLite, want: initProjectBack, prompts: 1, picks: 2},
		{name: "no goes back", key: "n", project: "swift-app", target: targetWendyLite, want: initProjectBack, prompts: 1, picks: 2},
		{name: "ctrl-c cancels", key: "\x03", project: "swift-app", target: targetWendyLite, prompts: 1, picks: 1, cancelled: true},
		{name: "native", project: "native-app", target: targetWendyLite, want: "native-app", wantLanguage: langC, picks: 1},
		{name: "dual runtime native", project: "dual-app", target: targetWendyLite, chooseLanguage: langC, want: "dual-app", wantLanguage: langC, picks: 1},
		{name: "dual runtime wasm", key: "y", project: "dual-app", target: targetWendyLite, chooseLanguage: langSwift, want: "dual-app", wantLanguage: langSwift, prompts: 1, picks: 1},
		{name: "dual runtime wasm declined", key: "\r", project: "dual-app", target: targetWendyLite, chooseLanguage: langSwift, want: initProjectBack, prompts: 1, picks: 2},
		{name: "manual", target: targetWendyLite, picks: 1},
		{name: "macOS", project: "swift-app", target: targetDarwin, want: "swift-app", picks: 1},
		{name: "Linux", project: "swift-app", target: targetWendyOS, want: "swift-app", picks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			meta := &repoMeta{
				Templates: []repoMetaTemplate{
					{Name: "swift-app", Targets: []string{tc.target}, Languages: []string{langSwift}},
					{Name: "native-app", Targets: []string{tc.target}, Languages: []string{langC}},
					{Name: "dual-app", Targets: []string{tc.target}, Languages: []string{langC, langSwift}},
				},
				Languages: []repoMetaLanguage{{Key: langSwift, Name: "Swift"}, {Key: langC, Name: "C"}},
			}
			originalPicker, originalConfirm, originalTerminal := pickInitRows, confirmInitWASM, isInteractiveTerminalFn
			t.Cleanup(func() {
				pickInitRows, confirmInitWASM, isInteractiveTerminalFn = originalPicker, originalConfirm, originalTerminal
			})
			isInteractiveTerminalFn = func() bool { return true }
			picks, prompts, languagePicks := 0, 0, 0
			group := initProjectGroups(meta, tc.target, true)[0]
			pickInitRows = func(title string, _ []tui.PickerItem, columns []tui.PickerColumn) (string, error) {
				if title == "What language will you use?" && tc.chooseLanguage != "" {
					languagePicks++
					return tc.chooseLanguage, nil
				}
				if title != "Choose a project for "+group.name || (len(columns) > 0) != (tc.target == targetWendyLite) {
					t.Fatalf("unexpected project screen %q, columns = %v", title, columns)
				}
				picks++
				if picks == 1 {
					return tc.project, nil
				}
				return initProjectBack, nil
			}
			confirmInitWASM = func(question string, _ ...tea.ProgramOption) (bool, error) {
				prompts++
				if question != "Continue with this WebAssembly project?" {
					t.Fatalf("unexpected confirmation: %q", question)
				}
				return tui.ConfirmDefaultNo(question, tea.WithInput(strings.NewReader(tc.key)), tea.WithOutput(io.Discard), tea.WithoutRenderer())
			}
			var opts initOptions
			output := captureStderr(t, func() {
				selected, err := pickInitProjectFromGroup(meta, group, &opts, true)
				if tc.cancelled {
					if !errors.Is(err, tui.ErrCancelled) {
						t.Fatalf("expected cancellation, got %v", err)
					}
				} else if err != nil || selected != tc.want {
					t.Fatalf("selected %q, err = %v; want %q", selected, err, tc.want)
				}
			})
			if opts.pickedTemplateLanguage != tc.wantLanguage {
				t.Fatalf("recorded language = %q, want %q", opts.pickedTemplateLanguage, tc.wantLanguage)
			}
			if tc.wantLanguage != "" {
				language, err := resolveTemplateLanguage(tc.target, tc.want, meta, opts)
				if err != nil || language != tc.wantLanguage {
					t.Fatalf("scaffold language = %q, error = %v; want %q", language, err, tc.wantLanguage)
				}
			}
			if (tc.chooseLanguage != "" && languagePicks != 1) || (tc.chooseLanguage == "" && languagePicks != 0) {
				t.Fatalf("unexpected language picker count: %d", languagePicks)
			}
			if picks != tc.picks || prompts != tc.prompts || strings.Count(output, "WebAssembly support is experimental.") != tc.prompts || strings.Count(output, "Start new applications as regular native ESP-IDF projects.") != tc.prompts {
				t.Fatalf("picks = %d, prompts = %d, output = %q", picks, prompts, output)
			}
			if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
				t.Fatalf("project picker wrote files before scaffolding: %v, %v", files, err)
			}
		})
	}
}

func TestPickInitProjectLegacyWASMReusesLanguageLookup(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == http.MethodHead && r.URL.Path == "/wendylabsinc/templates/test-branch/swift/legacy/template.json" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	originalURL, originalClient := templateRawBaseURL, templateLanguageProbeClient
	originalPicker, originalConfirm := pickInitRows, confirmInitWASM
	originalTerminal := isInteractiveTerminalFn
	t.Cleanup(func() {
		templateRawBaseURL, templateLanguageProbeClient = originalURL, originalClient
		pickInitRows, confirmInitWASM = originalPicker, originalConfirm
		isInteractiveTerminalFn = originalTerminal
	})
	isInteractiveTerminalFn = func() bool { return true }
	templateRawBaseURL, templateLanguageProbeClient = srv.URL, srv.Client()
	meta := &repoMeta{
		Templates: []repoMetaTemplate{{Name: "legacy", Targets: []string{targetWendyLite}}},
		Languages: []repoMetaLanguage{{Key: langSwift, Name: "Swift"}, {Key: langC, Name: "C"}},
	}
	pickInitRows = func(_ string, rows []tui.PickerItem, columns []tui.PickerColumn) (string, error) {
		if requests.Load() != 0 || columns[1].Value(rows[0]) != "" {
			t.Fatal("legacy languages should be unknown until the template is selected")
		}
		return "legacy", nil
	}
	prompts := 0
	confirmInitWASM = func(string, ...tea.ProgramOption) (bool, error) { prompts++; return true, nil }
	group := initProjectGroups(meta, targetWendyLite, false)[0]
	opts := initOptions{branch: "test-branch"}
	name, err := pickInitProjectFromGroup(meta, group, &opts, false)
	if err != nil || name != "legacy" || prompts != 1 {
		t.Fatalf("legacy selection = %q, error = %v, prompts = %d", name, err, prompts)
	}
	lang, err := resolveTemplateLanguage(targetWendyLite, name, meta, opts)
	if err != nil || lang != langSwift || requests.Load() != 2 {
		t.Fatalf("scaffold language = %q, error = %v, requests = %d; want swift and one probe per language", lang, err, requests.Load())
	}
}
