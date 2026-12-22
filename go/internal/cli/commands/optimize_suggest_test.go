package commands

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

func TestOptimizeTipThrottle(t *testing.T) {
	// Isolate the config dir to a temp HOME so we don't touch the real ~/.wendy.
	t.Setenv("HOME", t.TempDir())

	const key = "/some/project"

	if optimizeTipShownToday(key) {
		t.Fatalf("tip should not be marked shown before it is recorded")
	}

	recordOptimizeTipShown(key)

	if !optimizeTipShownToday(key) {
		t.Fatalf("tip should be marked shown for today after recording")
	}

	// A different project must not be throttled by the first one's record.
	if optimizeTipShownToday("/other/project") {
		t.Fatalf("throttle must be per-project, not global")
	}
}

type optimizeTipProvider struct {
	fakeProvider
	buildType string
}

func (p *optimizeTipProvider) SupportedBuildTypes() []string { return []string{p.buildType} }

func (p *optimizeTipProvider) Build(context.Context, models.ExternalDevice, string, string, string, bool) (*providers.BuiltApp, error) {
	return &providers.BuiltApp{ProviderKey: p.Key()}, nil
}

func (p *optimizeTipProvider) Run(_ context.Context, _ *providers.BuiltApp, _ bool, output chan<- providers.RunOutput) error {
	close(output)
	return nil
}

func TestOptimizeTipAfterProviderBuild(t *testing.T) {
	testProviderOptimizeTip(t, "build")
}

func TestOptimizeTipAfterProviderRun(t *testing.T) {
	testProviderOptimizeTip(t, "run")
}

func testProviderOptimizeTip(t *testing.T, command string) {
	for _, tc := range []struct {
		provider, buildType string
		files               map[string]string
		wantTip             bool
	}{
		{"wendy-lite", "esp-idf", map[string]string{"sdkconfig.defaults": ""}, false},
		{"docker", "docker", map[string]string{"Dockerfile": "FROM scratch\n", ".dockerignore": ".git\n"}, true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			chdirTo(t, t.TempDir())
			t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
			t.Setenv("WENDY_ANALYTICS", "false")
			t.Setenv("WENDY_NO_UPDATE_CHECK", "1")
			t.Setenv("WENDY_AGENT_SOCKET", "")
			if err := os.WriteFile("wendy.json", []byte(`{"appId":"com.example.tip"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, contents := range tc.files {
				if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var output bytes.Buffer
			oldFind, oldInteractive, oldStderr := findDeviceByIDFn, isInteractiveTerminalFn, terminaloutput.Stderr
			t.Cleanup(func() {
				findDeviceByIDFn, isInteractiveTerminalFn, terminaloutput.Stderr = oldFind, oldInteractive, oldStderr
			})
			findDeviceByIDFn = func(_ context.Context, id string) *SelectedDevice {
				return &SelectedDevice{
					External: &models.ExternalDevice{ID: id, ProviderKey: tc.provider},
					Provider: &optimizeTipProvider{fakeProvider: fakeProvider{key: tc.provider}, buildType: tc.buildType},
				}
			}
			isInteractiveTerminalFn = func() bool { return true }
			terminaloutput.Stderr = &output

			cmd := NewRootCmd()
			cmd.SetArgs([]string{command, "--device", tc.provider + ":fixture"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			t.Log(output.String())
			if gotTip := strings.Contains(output.String(), "wendy project optimize"); gotTip != tc.wantTip {
				t.Errorf("optimize tip shown = %v, want %v; output:\n%s", gotTip, tc.wantTip, output.String())
			}
		})
	}
}
