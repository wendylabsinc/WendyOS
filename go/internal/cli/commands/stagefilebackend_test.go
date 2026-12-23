package commands

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

// TestStagefileBackendLLB covers the selection order (flag beats env, env
// used when no flag, default is dockerfile) and the two hard-error cases: an
// unrecognised value, and an explicit llb request combined with the
// apple-container builder — which has no BuildKit daemon underneath it to
// solve an LLB definition against.
func TestStagefileBackendLLB(t *testing.T) {
	tests := []struct {
		name       string
		flag       string
		env        string
		builder    string
		wantLLB    bool
		wantErr    bool
		wantErrSub string
	}{
		{
			name:    "no flag, no env defaults to dockerfile",
			wantLLB: false,
		},
		{
			name:    "env alone selects llb",
			env:     "llb",
			wantLLB: true,
		},
		{
			name:    "env alone selects dockerfile explicitly",
			env:     "dockerfile",
			wantLLB: false,
		},
		{
			name:    "flag beats env when both set",
			flag:    "dockerfile",
			env:     "llb",
			wantLLB: false,
		},
		{
			name:    "flag beats env the other way",
			flag:    "llb",
			env:     "dockerfile",
			wantLLB: true,
		},
		{
			name:       "invalid flag value is an error",
			flag:       "buildx",
			wantErr:    true,
			wantErrSub: "--stagefile-backend",
		},
		{
			name:       "invalid env value is an error",
			env:        "buildx",
			wantErr:    true,
			wantErrSub: "WENDY_STAGEFILE_BACKEND",
		},
		{
			name:       "llb with apple-container builder is an error, not a fallback",
			flag:       "llb",
			builder:    imagebuild.ImageBuilderAppleContainer,
			wantErr:    true,
			wantErrSub: imagebuild.ImageBuilderAppleContainer,
		},
		{
			name:    "dockerfile with apple-container builder is fine",
			flag:    "dockerfile",
			builder: imagebuild.ImageBuilderAppleContainer,
			wantLLB: false,
		},
		{
			name:    "llb with docker builder is fine",
			flag:    "llb",
			builder: imagebuild.ImageBuilderDocker,
			wantLLB: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv(imagebuild.StagefileBackendEnvVar, tt.env)
			} else {
				t.Setenv(imagebuild.StagefileBackendEnvVar, "")
			}

			got, err := imagebuild.StagefileBackendLLB(tt.flag, tt.builder)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("stagefileBackendLLB(%q, %q) = nil error, want error", tt.flag, tt.builder)
				}
				if tt.wantErrSub != "" && !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("error = %q, want it to mention %q", err.Error(), tt.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("stagefileBackendLLB(%q, %q) unexpected error: %v", tt.flag, tt.builder, err)
			}
			if got != tt.wantLLB {
				t.Fatalf("stagefileBackendLLB(%q, %q) = %v, want %v", tt.flag, tt.builder, got, tt.wantLLB)
			}
		})
	}
}

func TestDirectStagefileLLBPlanPreservesVariantOptions(t *testing.T) {
	t.Setenv(imagebuild.StagefileBackendEnvVar, "")
	dir := t.TempDir()
	generated, _ := imagebuild.GeneratedBuildFileFor("prod.stagefile.yaml")
	opts := []stagefile.Option{
		stagefile.WithSource("prod.stagefile.yaml"),
		stagefile.WithGPUArch("sm_87"),
		stagefile.WithBuildProfile(stagefile.BuildProfileDebug),
		stagefile.WithROS2Runtime("jazzy", "rmw_cyclonedds_cpp"),
	}
	cliBuilder.RememberStagefileLLBPlan(dir, generated, "prod.stagefile.yaml", opts)

	ctx := imagebuild.WithStagefileBackend(context.Background(), imagebuild.StagefileBackendLLBValue)
	plan, ok, err := cliBuilder.DirectStagefileLLBPlan(ctx, dir, generated, imagebuild.ImageBuilderDocker)
	if err != nil {
		t.Fatalf("directStagefileLLBPlan: %v", err)
	}
	if !ok || plan.Source != "prod.stagefile.yaml" {
		t.Fatalf("plan = %#v, ok = %v", plan, ok)
	}
	if len(plan.Options) != len(opts) {
		t.Fatalf("options = %d, want %d", len(plan.Options), len(opts))
	}
}

func TestServicePlanBelongsToCurrentRun(t *testing.T) {
	dir := writeSwiftStagefileProject(t)
	ctx := imagebuild.WithStagefileBackend(t.Context(), imagebuild.StagefileBackendLLBValue)
	run := imagebuild.WithStagefileBuild(ctx)
	services := map[string]*appconfig.ServiceConfig{"app": {Context: "."}}
	plans := computeServicePlans(run, dir, "linux/arm64", imagebuild.StagefileBackendLLBValue, "", nil, services, nil, imagebuild.DebugStagefileOptions(true)...)
	generated := plans["app"].dockerfile
	if generated != imagebuild.GeneratedDockerfileName {
		t.Fatalf("unexpected planned build file %q", generated)
	}
	if _, ok, err := cliBuilder.DirectStagefileLLBPlan(run, dir, generated, imagebuild.ImageBuilderDocker); err != nil || !ok {
		t.Fatalf("current run lost its compiler plan: ok=%v err=%v", ok, err)
	}
	fresh := imagebuild.WithStagefileBuild(ctx)
	if _, ok, err := cliBuilder.DirectStagefileLLBPlan(fresh, dir, generated, imagebuild.ImageBuilderDocker); ok || err == nil {
		t.Fatalf("fresh run should report a missing compiler plan: ok=%v err=%v", ok, err)
	}
}

func TestDirectStagefileLLBPlanLeavesDockerfilesAlone(t *testing.T) {
	ctx := imagebuild.WithStagefileBackend(context.Background(), imagebuild.StagefileBackendLLBValue)
	if _, ok, err := cliBuilder.DirectStagefileLLBPlan(ctx, t.TempDir(), "Dockerfile", imagebuild.ImageBuilderDocker); err != nil || ok {
		t.Fatalf("directStagefileLLBPlan(Dockerfile) = ok %v, err %v", ok, err)
	}
}
