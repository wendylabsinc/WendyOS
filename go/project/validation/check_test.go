package validation_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/project/validation"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func projectFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, data := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCheckValidOfflineDoesNotRunHooksOrBuilders(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","hooks":{"postStart":{"cli":"touch SHOULD_NOT_EXIST"}}}`, "Dockerfile": "FROM scratch\nRUN touch /not-executed\n"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || !result.Valid || result.BuildType != "docker" || result.Compatibility.Status != "unknown" || len(result.Builds) != 1 {
		t.Fatalf("validation: %+v %v", result, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 2 {
		t.Fatalf("validation wrote project files: %v %v", entries, err)
	}
}

func TestCheckInvalidConfigurationHasActionableFindings(t *testing.T) {
	tests := []struct{ name, config, want string }{
		{"malformed", `{"appId":`, "JSON"},
		{"missing-app", `{}`, "appId"},
		{"unknown-entitlement", `{"appId":"robot","entitlements":[{"type":"not-real"}]}`, "unknown type"},
		{"null-service", `{"appId":"robot","services":{"api":null}}`, "null"},
		{"unsafe-service", `{"appId":"robot","services":{"Api_BAD":{"context":"."}}}`, "service"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := projectFixture(t, map[string]string{"wendy.json": tc.config, "Dockerfile": "FROM scratch\n"})
			result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
			if err != nil || result.Valid {
				t.Fatalf("accepted invalid config: %+v %v", result, err)
			}
			joined := ""
			for _, d := range result.Diagnostics {
				joined += d.Message
				if d.Field == "" || d.Fix == "" {
					t.Fatalf("nonactionable finding: %+v", d)
				}
			}
			if !strings.Contains(strings.ToLower(joined), strings.ToLower(tc.want)) {
				t.Fatalf("missing %q in %+v", tc.want, result.Diagnostics)
			}
		})
	}
}

func TestCheckUnknownKeysWarnWithoutRejectingValidConfig(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","entitlments":[]}`, "Dockerfile": "FROM scratch\n"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || !result.Valid || len(result.Diagnostics) != 1 || result.Diagnostics[0].Severity != "warning" {
		t.Fatalf("unknown key: %+v %v", result, err)
	}
}

func TestCheckMultiServiceContextsAndTopology(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		valid        bool
	}{
		{"valid", `{"appId":"robot","services":{"api":{"context":"api"},"worker":{"context":"worker","dependsOn":["api"]}}}`, true},
		{"cycle", `{"appId":"robot","services":{"api":{"context":"api","dependsOn":["worker"]},"worker":{"context":"worker","dependsOn":["api"]}}}`, false},
		{"missing", `{"appId":"robot","services":{"api":{"context":"missing"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := projectFixture(t, map[string]string{"wendy.json": tc.config, "api/Dockerfile": "FROM scratch\n", "worker/Containerfile": "FROM scratch\n"})
			result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
			if err != nil || result.Valid != tc.valid || result.BuildType != "multi-service" {
				t.Fatalf("multi-service: %+v %v", result, err)
			}
			if tc.valid && len(result.Builds) != 2 {
				t.Fatalf("missing builds: %+v", result)
			}
		})
	}
}

func TestCheckComposeCompanionDoesNotRequireContext(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","services":{"api":{"entitlements":[{"type":"http","port":8080}]}}}`, "compose.yaml": "services:\n  api:\n    image: nginx:latest\n    healthcheck:\n      test: ['CMD', 'true']\n"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || !result.Valid || result.BuildType != "compose" || len(result.Builds) != 1 {
		t.Fatalf("companion: %+v %v", result, err)
	}
	found := false
	for _, finding := range result.Diagnostics {
		found = found || finding.Field == "compose.services.api.healthcheck"
	}
	if !found {
		t.Fatalf("ignored Compose healthcheck not reported: %+v", result)
	}
}

func TestCheckComposeWithoutCompanionAndMissingBuildInput(t *testing.T) {
	root := projectFixture(t, map[string]string{"compose.yaml": "services:\n  api:\n    image: nginx:latest\n"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || !result.Valid {
		t.Fatalf("standalone Compose: %+v %v", result, err)
	}
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services:\n  api:\n    build: .\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || result.Valid {
		t.Fatalf("missing Dockerfile accepted: %+v %v", result, err)
	}
}

func TestCheckNativeProcessAndTargetCompatibility(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"native","platform":"darwin","run":{"command":"/usr/bin/true"}}`})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: &agentpb.GetAgentVersionResponse{Os: "darwin", CpuArchitecture: "arm64", Featureset: []string{"native-process"}}})
	if err != nil || !result.Valid || result.BuildType != "native-process" || result.Compatibility.Status != "compatible" {
		t.Fatalf("native project: %+v %v", result, err)
	}
	result, err = validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64"}})
	if err != nil || result.Valid || result.Compatibility.Status != "incompatible" {
		t.Fatalf("native/Linux mismatch lost: %+v %v", result, err)
	}
}

func TestCheckNativeProcessRequiresExplicitDarwinPlatform(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"native","run":{"command":"/usr/bin/true"}}`})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: &agentpb.GetAgentVersionResponse{Os: "darwin", CpuArchitecture: "arm64", Featureset: []string{"native-process"}}})
	if err != nil || result.Valid || result.Compatibility.Status != "incompatible" {
		t.Fatalf("native CLI platform rejection missed: %+v %v", result, err)
	}
}

func TestCheckOptionalHardwareEvidenceAndArchitecture(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","platform":"linux/arm64","entitlements":[{"type":"gpu"}]}`, "Dockerfile": "FROM scratch\n"})
	no := false
	for _, tc := range []struct {
		name   string
		device *agentpb.GetAgentVersionResponse
		want   string
		valid  bool
	}{
		{"unknown-hardware", &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64"}, "unknown", true},
		{"no-gpu", &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64", HasGpu: &no}, "incompatible", false},
		{"wrong-arch", &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "amd64"}, "incompatible", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: tc.device})
			if err != nil || result.Valid != tc.valid || result.Compatibility.Status != tc.want {
				t.Fatalf("compatibility: %+v %v", result, err)
			}
		})
	}
}

// Linux Agents report their distribution ID as the OS, not "linux" (WDY-4442).
func TestCheckLinuxDistributionIsALinuxTarget(t *testing.T) {
	platformCheck := func(t *testing.T, files map[string]string, deviceOS string) (bool, string) {
		t.Helper()
		result, err := validation.Check(context.Background(), validation.Options{ProjectPath: projectFixture(t, files), Device: &agentpb.GetAgentVersionResponse{Os: deviceOS, CpuArchitecture: "arm64"}})
		if err != nil || len(result.Compatibility.Checks) == 0 || result.Compatibility.Checks[0].Field != "platform" {
			t.Fatalf("no platform check: %+v %v", result, err)
		}
		if check := result.Compatibility.Checks[0]; result.Valid != (check.Status == "compatible") || result.Compatibility.Status != check.Status {
			t.Fatalf("verdict disagrees with the platform check: %+v", result)
		}
		return result.Valid, result.Compatibility.Checks[0].Message
	}
	linuxProject := map[string]string{"wendy.json": `{"appId":"x","version":"1.0.0","platform":"linux"}`, "Dockerfile": "FROM scratch\n"}
	for _, tc := range []struct {
		deviceOS string
		valid    bool
		message  string
	}{
		{"ubuntu", true, "Project linux/arm64 is supported by the linux/arm64 deployment path."},
		{"debian", true, "Project linux/arm64 is supported by the linux/arm64 deployment path."},
		{"wendyos", true, "Project linux/arm64 is supported by the linux/arm64 deployment path."},
		{"darwin", true, "Project linux/arm64 is supported by the darwin/arm64 deployment path."},
		{"windows", false, "Project resolves to linux/arm64; device reports windows/arm64."},
	} {
		t.Run(tc.deviceOS, func(t *testing.T) {
			if valid, message := platformCheck(t, linuxProject, tc.deviceOS); valid != tc.valid || message != tc.message {
				t.Fatalf("valid=%v message=%q, want valid=%v message=%q", valid, message, tc.valid, tc.message)
			}
		})
	}
	// A distribution is not a Mac: darwin projects stay refused there.
	darwinProject := map[string]string{"wendy.json": `{"appId":"native","platform":"darwin","run":{"command":"/usr/bin/true"}}`}
	if valid, message := platformCheck(t, darwinProject, "ubuntu"); valid || message != "Project resolves to darwin/arm64; device reports linux/arm64." {
		t.Fatalf("darwin project on a Linux distribution: valid=%v message=%q", valid, message)
	}
}

func TestCheckInvalidStagefileAndAmbiguousBuildVariants(t *testing.T) {
	for _, files := range []map[string]string{
		{"wendy.json": `{"appId":"robot"}`, "build.stagefile.yaml": "not-valid: [\n"},
		{"wendy.json": `{"appId":"robot"}`, "Dockerfile.a": "FROM scratch\n", "Dockerfile.b": "FROM scratch\n"},
		{"wendy.json": `{"appId":"robot"}`, "Dockerfile": "FROM scratch\nBOGUS instruction\n"},
		{"wendy.json": `{"appId":"robot"}`, "Dockerfile": "ARG FOO=bar\n"},
	} {
		root := projectFixture(t, files)
		result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
		if err != nil || result.Valid {
			t.Fatalf("invalid build accepted: %+v %v", result, err)
		}
	}
}

func TestCheckNativeExecutableMappingsAndFeatureGate(t *testing.T) {
	for _, executable := range []bool{false, true} {
		root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"native","platform":"darwin","run":{"command":"bin/app"},"files":[{"path":"source.sh","to":"bin/app"}]}`, "source.sh": "#!/bin/sh\nexit 0\n", "bin/app": "unmapped placeholder"})
		if executable {
			if err := os.Chmod(filepath.Join(root, "source.sh"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
		if err != nil || result.Valid != executable {
			t.Fatalf("executable=%v validation: %+v %v", executable, result, err)
		}
		if executable {
			result, err = validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: &agentpb.GetAgentVersionResponse{Os: "darwin", CpuArchitecture: "arm64"}})
			if err != nil || result.Valid || result.Compatibility.Status != "incompatible" {
				t.Fatalf("missing native feature passed: %+v %v", result, err)
			}
		}
	}
}

func TestCheckComposeIgnoresCompanionPlatformLikeCLI(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","platform":"darwin"}`, "compose.yaml": "services:\n  api:\n    image: nginx\n"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root, Device: &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64"}})
	if err != nil || !result.Valid || result.Compatibility.Status != "compatible" {
		t.Fatalf("Compose platform mismatch: %+v %v", result, err)
	}
}

func TestCheckRejectsLiteralMissingFilesAndEscapingBuildFile(t *testing.T) {
	root := projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot","files":[{"path":"*.py"}]}`, "Dockerfile": "FROM scratch\n", "main.py": "print('hi')"})
	result, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || result.Valid {
		t.Fatalf("unsupported wildcard passed: %+v %v", result, err)
	}
	outside := projectFixture(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	root = projectFixture(t, map[string]string{"wendy.json": `{"appId":"robot"}`})
	if err := os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(root, "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	result, err = validation.Check(context.Background(), validation.Options{ProjectPath: root})
	if err != nil || result.Valid {
		t.Fatalf("escaping Dockerfile passed: %+v %v", result, err)
	}
}

func TestCheckCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := validation.Check(ctx, validation.Options{ProjectPath: t.TempDir()}); got != nil || err != context.Canceled {
		t.Fatalf("canceled call returned %v, %v", got, err)
	}
}

func TestCheckUntrustedOverridesWithoutManifest(t *testing.T) {
	for _, kind := range []string{"native-process", "multi-service", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			got, err := validation.Check(context.Background(), validation.Options{ProjectPath: t.TempDir(), BuildType: kind})
			if err != nil || got.Valid || got.BuildType == kind {
				t.Fatalf("unsupported build override returned %+v, %v", got, err)
			}
			for _, d := range got.Diagnostics {
				if d.Severity == "error" && d.Field == "build_type" {
					return
				}
			}
			t.Fatalf("missing build_type diagnostic: %+v", got.Diagnostics)
		})
	}
}

func TestCheckComposeDependenciesAndInputLimit(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"cycle", "services:\n  api: {image: api, depends_on: [db]}\n  db: {image: db, depends_on: {api: {condition: service_started}}}\n", "cycle"},
		{"malformed", "services:\n  api: {image: api, depends_on: db}\n", "list or mapping"},
		{"oversize", strings.Repeat(" ", 2*1024*1024+1), "2 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := projectFixture(t, map[string]string{"compose.yaml": tc.body})
			got, err := validation.Check(context.Background(), validation.Options{ProjectPath: root})
			if err != nil || got.Valid {
				t.Fatalf("invalid Compose project returned %+v, %v", got, err)
			}
			for _, d := range got.Diagnostics {
				if d.Severity == "error" && strings.Contains(d.Message, tc.want) {
					return
				}
			}
			t.Fatalf("missing %q diagnostic: %+v", tc.want, got.Diagnostics)
		})
	}
}

func TestCheckRelativeProjectPath(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"docker":  {"demo/wendy.json": `{"appId":"demo"}`, "demo/Dockerfile": "FROM scratch\n"},
		"compose": {"demo/compose.yaml": "services:\n  api: {image: api}\n  db: {image: db}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(projectFixture(t, files), "demo")
			t.Chdir(dir)
			want, err := validation.Check(t.Context(), validation.Options{ProjectPath: dir})
			if err != nil || !want.Valid || want.BuildType != name {
				t.Fatalf("absolute path returned %+v, %v", want, err)
			}
			got, err := validation.Check(t.Context(), validation.Options{ProjectPath: "."})
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("relative path returned %+v, %v, want %+v", got, err, want)
			}
			empty, err := validation.Check(t.Context(), validation.Options{})
			if err != nil || empty.Valid || len(empty.Diagnostics) == 0 || empty.Diagnostics[0].Field != "project_path" {
				t.Fatalf("empty path returned %+v, %v", empty, err)
			}
		})
	}
}

func TestCheckCMakeInputLimit(t *testing.T) {
	dir := projectFixture(t, map[string]string{"CMakeLists.txt": "include($ENV{IDF_PATH}/tools/cmake/project.cmake)"})
	if err := os.Truncate(filepath.Join(dir, "CMakeLists.txt"), 2*1024*1024+1); err != nil {
		t.Fatal(err)
	}
	got, err := validation.Check(t.Context(), validation.Options{ProjectPath: dir})
	if err != nil || got.Valid || got.BuildType == "esp-idf" {
		t.Fatalf("oversized CMake input returned %+v, %v", got, err)
	}
	for _, d := range got.Diagnostics {
		if d.Severity == "error" && strings.Contains(d.Message, "CMakeLists.txt") && strings.Contains(d.Message, "2 MiB") {
			return
		}
	}
	t.Fatalf("missing size limit diagnostic: %+v", got.Diagnostics)
}
