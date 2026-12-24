package litebuild

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
)

// TestPythonParity checks that the Go configurator gives the same
// sdkconfig.wendy text and the same warnings as the Python configurator of
// wendy-lite (tools/configurator/solve.py), with the live master
// configuration of wendy-lite. It compares:
//
//   - migration/<old_conf>: each entry of
//     tools/configurator/conf_migration.yaml, solved directly and through
//     the questions; migration/simulator_<profile>: each simulator profile
//     of the master configuration, in the same way;
//   - all/<NAME=VALUE ...>: each combination of answers that the questions
//     allow.
//
// It needs git, network and a Python with PyYAML, so it runs only with
// WENDY_LITE_PARITY=1. Then a missing tool is a failure, not a skip:
//
//	WENDY_LITE_PARITY=1 go test ./internal/cli/litebuild -run TestPythonParity
//
// By default it clones the wendy-lite version that the CLI builds by
// default, the latest release (see ResolveSource), and makes a Python
// virtual environment with uv. Optional variables replace them:
//
//   - WENDY_LITE_VERSION: the wendy-lite version to clone, as the --version
//     of wendy install takes it: X.Y.Z, a branch or a commit hash;
//   - WENDY_LITE_DIR: a wendy-lite checkout (an absolute path, or relative
//     to this package directory), instead of a clone;
//   - WENDY_LITE_PYTHON: a Python with PyYAML, for example the ESP-IDF
//     Python.
func TestPythonParity(t *testing.T) {
	if os.Getenv("WENDY_LITE_PARITY") != "1" {
		t.Skip("set WENDY_LITE_PARITY=1 to compare with the Python configurator of wendy-lite")
	}
	dir := wendyLiteSources(t)
	py := pythonSolver{python: pythonWithYAML(t), dir: dir}
	if _, err := os.Stat(py.script()); err != nil {
		t.Fatalf("wendy-lite has no Python configurator: %v", err)
	}
	hasBoard := hasBoardOption(t, dir)
	m, err := LoadFile(MasterConfPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewConfigurator(m, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("migration", func(t *testing.T) {
		for _, mc := range append(migrationCases(t, dir, m), simulatorCases(m)...) {
			t.Run(mc.name, func(t *testing.T) {
				// The Go work runs before t.Parallel: one at a time.
				sol, err := c.solver.Evaluate(mc.inputs, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !sol.Allowed() {
					t.Fatal(NotAllowedText(sol.Forbidden))
				}
				if missing := c.solver.FindMissing(sol.Values, c.required); len(missing) > 0 {
					t.Fatalf("missing: %v", missing)
				}
				answers := map[string]string{}
				for name, v := range mc.inputs {
					answers[name] = m.Attributes[name].Key(v)
				}
				p := newScripted(t, answers)
				res, err := c.Run(p)
				if err != nil {
					t.Fatalf("questions: %v", err)
				}

				t.Parallel()
				want, wantWarnings := py.solve(t, m.Assignments(mc.inputs))
				checkSdkconfig(t, "solver", goSdkconfig(m, mc.inputs, sol, hasBoard), want)
				checkWarnings(t, "solver", warningMessages(sol.Warnings), wantWarnings)
				checkWarnings(t, "questions: reported", p.warned, wantWarnings)
				// An only allowed value is an input of the questions, but
				// not of the case: then only the rule lines are the same.
				checkSdkconfig(t, "questions: sdkconfig lines", sdkconfigLines(res.Solution.Sdkconfig), ruleLines(t, want))
				if len(res.Inputs) == len(mc.inputs) {
					checkSdkconfig(t, "questions", goSdkconfig(m, res.Inputs, res.Solution, hasBoard), want)
				}
			})
		}
	})

	t.Run("all", func(t *testing.T) {
		results := combinations(t, c)
		warned := 0
		for _, r := range results {
			if len(r.res.Solution.Warnings) > 0 {
				warned++
			}
		}
		t.Logf("%d answer combinations, %d with a warning", len(results), warned)
		for _, r := range results {
			args := m.Assignments(r.res.Inputs)
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				want, wantWarnings := py.solve(t, args)
				checkSdkconfig(t, "questions", goSdkconfig(m, r.res.Inputs, r.res.Solution, hasBoard), want)
				checkWarnings(t, "questions", warningMessages(r.res.Solution.Warnings), wantWarnings)
				checkWarnings(t, "questions: reported", r.warned, wantWarnings)
			})
		}
	})
}

// wendyLiteSources returns the wendy-lite checkout: WENDY_LITE_DIR, else a
// clone of WENDY_LITE_VERSION, by default the latest release, as the CLI
// clones it.
func wendyLiteSources(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv("WENDY_LITE_DIR"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("wendy-lite: %s, commit %s", abs, gitCommit(abs))
		return abs
	}
	ctx := context.Background()
	url := espidftoolchain.WendyLiteGitURL
	src, err := ResolveSource(ctx, url, false, os.Getenv("WENDY_LITE_VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := LookupMasterConf(ctx, url, src.Commit); err != nil {
		t.Fatal(err)
	} else if !ok {
		t.Fatalf("wendy-lite %s has no %s: set WENDY_LITE_VERSION or WENDY_LITE_DIR", src, MasterConfFile)
	}
	dir, err := PrepareSources(ctx, t.TempDir(), url, src, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func gitCommit(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// pythonWithYAML returns a Python with PyYAML: WENDY_LITE_PYTHON, else the
// Python of a new uv virtual environment with PyYAML.
func pythonWithYAML(t *testing.T) string {
	t.Helper()
	if python := os.Getenv("WENDY_LITE_PYTHON"); python != "" {
		return python
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Fatal("uv is not installed: install uv, or set WENDY_LITE_PYTHON to a Python with PyYAML")
	}
	venv := filepath.Join(t.TempDir(), "venv")
	python := filepath.Join(venv, "bin", "python")
	if runtime.GOOS == "windows" {
		python = filepath.Join(venv, "Scripts", "python.exe")
	}
	for _, args := range [][]string{
		{"venv", "--quiet", venv},
		{"pip", "install", "--quiet", "--python", python, "pyyaml"},
	} {
		cmd := exec.Command(uv, args...)
		cmd.Dir = filepath.Dir(venv) // not in a Python project
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("uv %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	return python
}

// pythonSolver runs solve.py of a wendy-lite checkout.
type pythonSolver struct {
	python string
	dir    string // wendy-lite checkout
}

func (p pythonSolver) script() string {
	return filepath.Join(p.dir, "tools", "configurator", "solve.py")
}

// solve returns the sdkconfig text of solve.py for the NAME=VALUE
// arguments, without the first header line (it has the master
// configuration path), and the messages of its "warning: " lines on
// stderr.
func (p pythonSolver) solve(t *testing.T, args []string) (string, []string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "sdkconfig.wendy")
	cmd := exec.Command(p.python, append([]string{p.script(), "--conf", MasterConfPath(p.dir), "-o", out}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("solve.py %s: %v\n%s%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	var warnings []string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if message, ok := strings.CutPrefix(line, "warning: "); ok {
			warnings = append(warnings, message)
		}
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	if !strings.HasPrefix(first, "# Generated by") {
		t.Fatalf("solve.py: first line %q, want the \"# Generated by\" header", first)
	}
	return rest, warnings
}

// warningMessages returns the messages of warn rules.
func warningMessages(rules []*Rule) []string {
	messages := make([]string, len(rules))
	for i, rule := range rules {
		messages[i] = rule.Warning.Message
	}
	return messages
}

// checkWarnings compares warning messages, in any order: Run reports a
// warning when an answer gives it.
func checkWarnings(t *testing.T, what string, got, want []string) {
	t.Helper()
	got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Errorf("%s: warnings differ from solve.py: Go %q, Python %q", what, got, want)
	}
}

// hasBoardOption checks the selected Wendy Lite source for the Kconfig
// option introduced with solve.py's board metadata.
func hasBoardOption(t *testing.T, dir string) bool {
	t.Helper()
	path := filepath.Join(dir, "components", "wendy_core", "Kconfig")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(BoardOption, "CONFIG_")
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "config" && fields[1] == name {
			return true
		}
	}
	return false
}

// goSdkconfig returns the Go sdkconfig text in the selected solve.py format.
func goSdkconfig(m *Model, inputs map[string]any, sol *Solution, hasBoard bool) string {
	header := m.Header(inputs)[1:]
	text := m.SdkconfigText(header, inputs, sol)
	if hasBoard {
		return text
	}

	lines := strings.SplitAfter(text, "\n")
	boardIndex := len(header) + 1
	if boardIndex < len(lines) && strings.HasPrefix(lines[boardIndex], BoardOption+"=") {
		lines = slices.Delete(lines, boardIndex, boardIndex+1)
	}
	return strings.Join(lines, "")
}

// ruleLines returns the rule lines of an sdkconfig text: without the header
// comments, the build profile line and the board line. Wendy Lite versions
// older than CONFIG_WENDY_BOARD have no board line.
func ruleLines(t *testing.T, text string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for len(lines) > 0 && (strings.HasPrefix(lines[0], "# Generated by") ||
		strings.HasPrefix(lines[0], "# Values file:") || strings.HasPrefix(lines[0], "# Command line:")) {
		lines = lines[1:]
	}
	if len(lines) == 0 || !strings.HasPrefix(lines[0], BuildProfileOption+"=") {
		t.Fatalf("no %s line after the header:\n%s", BuildProfileOption, text)
	}
	lines = lines[1:]
	if len(lines) > 0 && strings.HasPrefix(lines[0], BoardOption+"=") {
		lines = lines[1:]
	}
	return sdkconfigLines(lines)
}

func sdkconfigLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// checkSdkconfig reports the first different line and both texts.
func checkSdkconfig(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	i := 0
	for i < len(g) && i < len(w) && g[i] == w[i] {
		i++
	}
	line := func(lines []string) string {
		if i < len(lines) {
			return fmt.Sprintf("%q", lines[i])
		}
		return "end of text"
	}
	t.Errorf("%s: differs from solve.py at line %d: Go %s, Python %s\n--- Go\n%s--- Python\n%s",
		what, i+1, line(g), line(w), got, want)
}

type migrationCase struct {
	name   string
	inputs map[string]any
}

// migrationCases reads tools/configurator/conf_migration.yaml: the new_conf
// values of each entry.
func migrationCases(t *testing.T, dir string, m *Model) []migrationCase {
	t.Helper()
	path := filepath.Join(dir, "tools", "configurator", "conf_migration.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		OldConf string         `yaml:"old_conf"`
		NewConf map[string]any `yaml:"new_conf"`
	}
	if err := yaml.Unmarshal(data, &entries); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if len(entries) == 0 {
		t.Fatalf("%s: no entries", path)
	}
	cases := make([]migrationCase, 0, len(entries))
	for _, e := range entries {
		inputs := map[string]any{}
		for name, raw := range e.NewConf {
			attr := m.Attributes[name]
			if attr == nil {
				t.Fatalf("%s: %s: unknown attribute %s", path, e.OldConf, name)
			}
			v, err := attr.Normalize(raw)
			if err != nil {
				t.Fatalf("%s: %s: %v", path, e.OldConf, err)
			}
			inputs[name] = v
		}
		cases = append(cases, migrationCase{e.OldConf, inputs})
	}
	return cases
}

// simulatorCases returns the input values of each simulator profile of the
// master configuration.
func simulatorCases(m *Model) []migrationCase {
	var cases []migrationCase
	for _, profile := range slices.Sorted(maps.Keys(m.Simulators)) {
		cases = append(cases, migrationCase{"simulator " + profile, maps.Clone(m.Simulators[profile])})
	}
	return cases
}

// maxCombinations stops combinations when the master configuration has
// more answer combinations than a test can check.
const maxCombinations = 5000

// walkResult is the result of one walk, with the warnings that Run
// reported.
type walkResult struct {
	res    *Result
	warned []string
}

// combinations runs the questions once for each combination of answers: a
// depth-first walk over the choices, the last question first.
func combinations(t *testing.T, c *Configurator) []walkResult {
	t.Helper()
	var results []walkResult
	var prefix []int
	for {
		w := &walker{c: c, prefix: prefix}
		res, err := c.Run(w)
		if err != nil {
			t.Fatalf("answers %v: %v", w.chosen, err)
		}
		results = append(results, walkResult{res, w.warned})
		if len(results) > maxCombinations {
			t.Fatalf("more than %d answer combinations", maxCombinations)
		}
		i := len(w.chosen) - 1
		for i >= 0 && w.chosen[i] == w.counts[i]-1 {
			i--
		}
		if i < 0 {
			return results
		}
		prefix = append(w.chosen[:i:i], w.chosen[i]+1)
	}
}

// walker is a Prompter that gives the choices of prefix, then the first
// choice of each next question.
type walker struct {
	c      *Configurator
	prefix []int    // the choices to give first
	chosen []int    // the choice of each question
	counts []int    // the number of choices of each question
	warned []string // the messages of Warn
}

func (w *walker) choose(n int) int {
	i := 0
	if k := len(w.chosen); k < len(w.prefix) {
		i = w.prefix[k]
	}
	w.chosen = append(w.chosen, i)
	w.counts = append(w.counts, n)
	return i
}

func (w *walker) Select(q Question) (int, error) { return w.choose(len(q.Options)), nil }

func (w *walker) Confirm(Question) (bool, error) { return w.choose(2) == 1, nil }

// Text chooses one of the values that the rules tell apart.
func (w *walker) Text(q Question, validate func(string) error) (string, error) {
	var texts []string
	for _, v := range w.c.representatives(q.Attr) {
		if text := q.Attr.Key(v); validate(text) == nil {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return "", fmt.Errorf("%s: no allowed value to try", q.Attr.Name)
	}
	return texts[w.choose(len(texts))], nil
}

func (w *walker) Info(*Attribute, any, string) {}

func (w *walker) Warn(warning Warning) { w.warned = append(w.warned, warning.Message) }
