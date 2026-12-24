// Package projectenv resolves the process environment and restart policy
// from an app configuration on the deployment host.
package projectenv

import (
	"os"
	"sort"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// expandEnvMap resolves one `env` map from wendy.json into expanded key/value
// pairs. Values may reference host environment variables via ${VAR} (or $VAR);
// they are expanded here, on the deploy host, since the agent has no access to
// this shell's environment. An entry whose value expands to empty is dropped so
// the container falls back to its own built-in default rather than receiving an
// empty override.
func expandEnvMap(env map[string]string, into map[string]string) {
	for k, v := range env {
		if expanded := os.Expand(v, os.Getenv); expanded != "" {
			into[k] = expanded
		}
	}
}

// sortedEnvEntries renders expanded env as the sorted "KEY=VALUE" list carried
// by CreateContainerRequest.Env. Sorting keeps requests deterministic; the
// agent re-validates every entry (POSIX key, blocked prefixes) before applying
// it.
func sortedEnvEntries(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// Merge applies already-expanded environments in precedence order.
// Overrides are literal, including empty values; repeated keys use the last
// value. Sorting and deduplication make fingerprints describe the actual env.
func Merge(layers ...[]string) []string {
	merged := map[string]string{}
	for _, entries := range layers {
		for _, entry := range entries {
			if key, value, ok := strings.Cut(entry, "="); ok {
				merged[key] = value
			}
		}
	}
	return sortedEnvEntries(merged)
}

// Service resolves the env for one service of a multi-service app:
// the app-level env is the default and the service's own env overrides it key
// by key, matching how a service's resources override the app's.
func Service(appCfg *appconfig.AppConfig, svc *appconfig.ServiceConfig) []string {
	merged := map[string]string{}
	if appCfg != nil {
		expandEnvMap(appCfg.Env, merged)
	}
	if svc != nil {
		expandEnvMap(svc.Env, merged)
	}
	return sortedEnvEntries(merged)
}

// Resolve is the whole-app env for deploy paths that build one
// CreateContainerRequest rather than one per service: the app-level env plus
// every service's env merged over it.
func Resolve(appCfg *appconfig.AppConfig) []string {
	if appCfg == nil {
		return nil
	}
	merged := map[string]string{}
	expandEnvMap(appCfg.Env, merged)

	// Sort service names so cross-service key collisions resolve deterministically.
	svcNames := make([]string, 0, len(appCfg.Services))
	for name := range appCfg.Services {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)
	for _, name := range svcNames {
		if svc := appCfg.Services[name]; svc != nil {
			expandEnvMap(svc.Env, merged)
		}
	}
	return sortedEnvEntries(merged)
}

// RestartPolicy maps a validated wendy.json policy to the agent's wire format.
// An omitted policy leaves the choice to the agent.
func RestartPolicy(cfg *appconfig.AppConfig) *agentpb.RestartPolicy {
	mode := agentpb.RestartPolicyMode_DEFAULT
	if cfg != nil {
		switch cfg.RestartPolicy {
		case "no":
			mode = agentpb.RestartPolicyMode_NO
		case "on-failure":
			mode = agentpb.RestartPolicyMode_ON_FAILURE
		case "unless-stopped":
			mode = agentpb.RestartPolicyMode_UNLESS_STOPPED
		}
	}
	return &agentpb.RestartPolicy{Mode: mode}
}

// Effective applies literal deployment overrides to each selected service.
func Effective(appCfg *appconfig.AppConfig, services map[string]*appconfig.ServiceConfig, overrides []string) map[string][]string {
	envs := make(map[string][]string, len(services))
	for name, svc := range services {
		envs[name] = Merge(Service(appCfg, svc), overrides)
	}
	return envs
}
