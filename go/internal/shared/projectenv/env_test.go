package projectenv

import (
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestResolveAndOverride(t *testing.T) {
	t.Setenv("PORT", "3210")
	t.Setenv("NOT_SET", "")
	cfg := &appconfig.AppConfig{Env: map[string]string{"MODE": "base", "PORT": "$PORT", "MISSING": "$NOT_SET"}, Services: map[string]*appconfig.ServiceConfig{
		"a": {Env: map[string]string{"MODE": "a"}},
		"z": {Env: map[string]string{"MODE": "z"}},
	}}
	if got := Resolve(cfg); !slices.Equal(got, []string{"MODE=z", "PORT=3210"}) {
		t.Fatalf("whole app env %v", got)
	}
	if got := Service(cfg, cfg.Services["a"]); !slices.Equal(got, []string{"MODE=a", "PORT=3210"}) {
		t.Fatalf("service env %v", got)
	}
	if got := Merge(Resolve(cfg), []string{"MODE=", "PORT=$PORT"}); !slices.Equal(got, []string{"MODE=", "PORT=$PORT"}) {
		t.Fatalf("literal overrides %v", got)
	}
}

func TestRestartPolicy(t *testing.T) {
	for value, want := range map[string]agentpb.RestartPolicyMode{"": agentpb.RestartPolicyMode_DEFAULT, "no": agentpb.RestartPolicyMode_NO, "on-failure": agentpb.RestartPolicyMode_ON_FAILURE, "unless-stopped": agentpb.RestartPolicyMode_UNLESS_STOPPED} {
		if got := RestartPolicy(&appconfig.AppConfig{RestartPolicy: value}).GetMode(); got != want {
			t.Fatalf("%q = %v, want %v", value, got, want)
		}
	}
}
