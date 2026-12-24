package imagebuild

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

func TestStagefilePlansStayWithTheirBuild(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "fixture") }))
	defer server.Close()
	source := fmt.Sprintf(`version: 1
stages:
  - name: app
    from: swift:6.0
    pin: false
    download:
      - url: %s/model
        dest: /app/model
    build:
      lang: swift
    entrypoint:
      exec: [/app]
`, server.URL)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, StagefileSourceName), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := WithStagefileBackend(t.Context(), StagefileBackendLLBValue)
	var notices [2]int
	hosts := []*Builder{New(), New()}
	for i, b := range hosts {
		b.Notice = func(string, ...any) { notices[i]++ }
		if _, err := b.CompileStagefile(dir, StagefileSourceName, "", DebugStagefileOptions(i == 1)...); err != nil {
			t.Fatal(err)
		}
	}
	for i, b := range hosts {
		plan, ok, err := b.DirectStagefileLLBPlan(ctx, dir, GeneratedDockerfileName, ImageBuilderDocker)
		if err != nil || !ok {
			t.Fatalf("plan %d: ok=%t err=%v", i, ok, err)
		}
		if err := os.Remove(filepath.Join(dir, stagefile.LockName(StagefileSourceName))); err != nil {
			t.Fatal(err)
		}
		notices = [2]int{}
		text, _, err := stagefile.CompileFile(dir, "", plan.Options...)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "-c "+[]string{"release", "debug"}[i]) || notices[i] != 1 || notices[1-i] != 0 {
			t.Fatalf("plan %d notices=%v text=%s", i, notices, text)
		}
		plan.Options[0] = nil
		again, _, _ := b.DirectStagefileLLBPlan(ctx, dir, GeneratedDockerfileName, ImageBuilderDocker)
		if again.Options[0] == nil {
			t.Fatal("caller mutated stored plan")
		}
	}
	if _, ok, err := New().DirectStagefileLLBPlan(ctx, dir, GeneratedDockerfileName, ImageBuilderDocker); err == nil || ok {
		t.Fatal("fresh builder inherited plan")
	}
	host := hosts[0]
	scoped := WithStagefileBuild(ctx)
	if _, err := host.ForBuild(scoped).CompileStagefile(dir, StagefileSourceName, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := host.DirectStagefileLLBPlan(scoped, dir, GeneratedDockerfileName, ImageBuilderDocker); err != nil || !ok {
		t.Fatalf("missing scoped plan: %v", err)
	}
	if _, ok, err := hosts[1].DirectStagefileLLBPlan(scoped, dir, GeneratedDockerfileName, ImageBuilderDocker); err == nil || ok {
		t.Fatal("another builder inherited a scoped plan")
	}
	if _, ok, err := host.DirectStagefileLLBPlan(WithStagefileBuild(ctx), dir, GeneratedDockerfileName, ImageBuilderDocker); err == nil || ok {
		t.Fatal("next invocation inherited plan")
	}
}
