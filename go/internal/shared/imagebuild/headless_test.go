package imagebuild_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

func isolatedProject(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(name, home)
	}
	t.Setenv("DOCKER_CONFIG", filepath.Join(home, ".docker"))
	t.Setenv("WENDY_TIMING", "1")
	t.Setenv("WENDY_STAGEFILE_BACKEND", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestHeadlessExportUsesCallerHooksAndMasksArguments(t *testing.T) {
	dir := isolatedProject(t)
	b := imagebuild.New()
	if b.Interactive() || b.Certificate() != nil || b.PhaseTimer != nil {
		t.Fatal("builder inherited terminal policy or credentials")
	}
	if _, err := b.Select(nil, ""); err == nil {
		t.Fatal("expected an explicit selection")
	}
	var marks []string
	b.PhaseTimer = func() func(string) { return func(label string) { marks = append(marks, label) } }
	var stream, log bytes.Buffer
	b.ExportBuilder = func(context.Context, io.Writer) (string, error) { return "test-builder", nil }
	called := false
	b.Export = func(_ context.Context, cwd string, args, env []string, stdout, stderr io.Writer) error {
		called = true
		if cwd != dir || stdout != &stream || stderr != stdout || !slices.Contains(args, "TOKEN=private-value") || !slices.Contains(args, "test-builder") {
			t.Fatalf("unexpected export request %v", args)
		}
		return nil
	}
	err := b.BuildImageWithBuildxOCIExport(t.Context(), dir, "Dockerfile", "linux/arm64", map[string]string{"TOKEN": "private-value"}, t.TempDir(), true, &stream, &log)
	if err != nil || !called || len(marks) != 3 || strings.Contains(log.String(), "private-value") || !strings.Contains(log.String(), "TOKEN=<redacted>") {
		t.Fatalf("called=%v, timing=%v, output=%q, err=%v", called, marks, log.String(), err)
	}
}

func TestHeadlessExportCancellationStopsBeforeSolve(t *testing.T) {
	dir := isolatedProject(t)
	b := imagebuild.New()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.ExportBuilder = func(context.Context, io.Writer) (string, error) { cancel(); return "test-builder", nil }
	b.Export = func(context.Context, string, []string, []string, io.Writer, io.Writer) error {
		t.Fatal("exported on cancellation")
		return nil
	}
	err := b.BuildImageWithBuildxOCIExport(ctx, dir, "Dockerfile", "linux/arm64", nil, t.TempDir(), true, io.Discard, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if imagebuild.BuildLock.Refs != 0 {
		t.Fatal("leaked setup lock")
	}
}

type provisioned struct {
	pb.WendyProvisioningServiceClient
}

func (provisioned) IsProvisioned(context.Context, *pb.IsProvisionedRequest, ...grpc.CallOption) (*pb.IsProvisionedResponse, error) {
	return &pb.IsProvisionedResponse{Response: &pb.IsProvisionedResponse_Provisioned{Provisioned: &pb.ProvisionedResponse{}}}, nil
}
func TestHeadlessRegistryRequiresCallerIdentity(t *testing.T) {
	b := imagebuild.New()
	conn := &grpcclient.AgentConnection{ProvisioningService: provisioned{}}
	err := b.RequireRegistryAuth(t.Context(), conn)
	if !errors.Is(err, imagebuild.ErrRegistryAuth) || strings.Contains(err.Error(), "wendy auth") {
		t.Fatalf("expected host-neutral authentication error, got %v", err)
	}
	conn.CertInfo = &config.CertificateInfo{}
	b.Certificate = func() *config.CertificateInfo {
		t.Fatal("requested fallback credentials for authenticated session")
		return nil
	}
	if err := b.RequireRegistryAuth(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
}

func TestHeadlessFingerprintTracksOnlyAgentHook(t *testing.T) {
	dir := isolatedProject(t)
	b := imagebuild.New()
	digest, pinned, err := b.PinnedBuildInputHash(dir, "Dockerfile", "linux/arm64", "", nil, nil)
	if err != nil || !pinned {
		t.Fatalf("fingerprint %q, pinned %v, err %v", digest, pinned, err)
	}
	fingerprint := func(agent, host string) string {
		cfg := &appconfig.AppConfig{AppID: "demo", Hooks: &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{CLI: host, Agent: agent}}}
		hash, err := imagebuild.ComputeDeployDesiredHash(digest, cfg, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if fingerprint("a", "x") != fingerprint("a", "y") || fingerprint("a", "x") == fingerprint("b", "x") {
		t.Fatal("host hook affected device identity or agent hook was omitted")
	}
}

func TestAppleContextDiagnosticReadsSplitTransfers(t *testing.T) {
	m := &imagebuild.AppleContainerBuildContextMonitor{ContextPath: "/tmp/project", PathInTmp: true, Stats: imagebuild.AppleContainerContextStats{FileCount: 1}}
	for _, piece := range []string{"#4 transferring context: 2", "B\r\n"} {
		_, _ = io.WriteString(m, piece)
	}
	if got := m.Diagnosis(); !strings.Contains(got, "(2 B)") {
		t.Fatalf("diagnosis: %s", got)
	}
	_, _ = io.WriteString(m, "#4 transferring context: 1.50 KiB\n")
	if got := m.Diagnosis(); got != "" {
		t.Fatalf("unexpected diagnosis: %s", got)
	}
}
