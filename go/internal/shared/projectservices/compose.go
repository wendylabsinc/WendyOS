package projectservices

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/distribution/reference"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"gopkg.in/yaml.v3"
)

// NormalizeImageRef canonicalises a Docker short reference (e.g.
// "python:3.11-slim", "nginx") to a fully-qualified form
// ("docker.io/library/python:3.11-slim") that the agent's containerd
// reference parser accepts. References that already include a registry,
// digest, or tag pass through unchanged. When parsing fails (malformed
// reference), the original input is returned and the agent surfaces the
// resulting error.
func NormalizeImageRef(ref string) string {
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	return reference.TagNameOnly(named).String()
}

// ComposeCommand returns the command for a service as a slice. Sequence form
// preserves each argv element verbatim. Scalar form is shell-split into argv
// tokens, matching docker-compose's documented behaviour.
func ComposeCommand(svc projectinput.ComposeService) []string {
	if svc.Command.IsZero() {
		return nil
	}
	switch svc.Command.Kind {
	case yaml.ScalarNode:
		return ShellSplit(svc.Command.Value)
	case yaml.SequenceNode:
		var parts []string
		_ = svc.Command.Decode(&parts)
		return parts
	}
	return nil
}

// ComposeArgv splits a service's command into a (cmd, extraArgs) pair suitable
// for CreateContainerRequest.Cmd / UserArgs. cmd is guaranteed to be a single
// shell-safe token (no whitespace) so the agent's strings.Fields(cmd) split is
// a no-op; the remaining argv tokens flow through UserArgs unchanged so
// arguments containing whitespace (e.g. a `-c <script>` body) are preserved.
func ComposeArgv(svc projectinput.ComposeService) (string, []string) {
	parts := ComposeCommand(svc)
	if len(parts) == 0 {
		return "", nil
	}
	return parts[0], parts[1:]
}

// ShellSplit performs minimal POSIX-style splitting on a string command:
// whitespace separates tokens, and pairs of single or double quotes group a
// run of characters into one token. Backslash escapes are not interpreted —
// callers needing those should use the YAML sequence form.
func ShellSplit(s string) []string {
	var (
		tokens []string
		cur    strings.Builder
		quote  rune
		inTok  bool
	)
	flush := func() {
		if inTok {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inTok = false
		}
	}
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			inTok = true
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	flush()
	return tokens
}

// ComposeEnv returns environment variables for a service as KEY=VALUE strings.
// Mapping values may be strings, numbers, bools, or null (inherit from process env).
// Sequence entries may be "KEY=VALUE" or bare "KEY" (inherit from process env).
func ComposeEnv(svc projectinput.ComposeService) []string {
	if svc.Environment.IsZero() {
		return nil
	}
	var result []string
	switch svc.Environment.Kind {
	case yaml.MappingNode:
		var m map[string]any
		if err := svc.Environment.Decode(&m); err == nil {
			for k, v := range m {
				if v == nil {
					if inherited, ok := os.LookupEnv(k); ok {
						result = append(result, k+"="+inherited)
					}
					continue
				}
				result = append(result, k+"="+fmt.Sprint(v))
			}
		}
		// Mapping nodes decode into a Go map, whose iteration order is
		// deliberately randomized. Keep this representation canonical so
		// build-input and watch desired-state hashes do not change between
		// otherwise identical deploy cycles.
		sort.Strings(result)
	case yaml.SequenceNode:
		var list []string
		if err := svc.Environment.Decode(&list); err == nil {
			for _, entry := range list {
				if strings.Contains(entry, "=") {
					result = append(result, entry)
					continue
				}
				if inherited, ok := os.LookupEnv(entry); ok {
					result = append(result, entry+"="+inherited)
				}
			}
		}
	}
	return result
}

// ComposeRestartPolicy converts a compose restart string to a proto RestartPolicy.
func ComposeRestartPolicy(restart string) *agentpb.RestartPolicy {
	switch restart {
	case "always", "unless-stopped":
		return &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_UNLESS_STOPPED}
	case "on-failure":
		return &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_ON_FAILURE}
	case "no", "":
		return &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_NO}
	default:
		return &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_DEFAULT}
	}
}

// ComposeAppID returns the app identity used to filter session logs.
// Companion configs supply that identity directly; otherwise a single service
// uses its generated app ID and a service group uses the project name.
func ComposeAppID(projectName string, companion *appconfig.AppConfig, svcCfgs map[string]*appconfig.AppConfig) string {
	if companion != nil {
		return companion.AppID
	}
	if len(svcCfgs) == 1 {
		for _, cfg := range svcCfgs {
			return cfg.AppID
		}
	}
	return projectName
}

// ComposeAppLevelAgentHookDropped reports whether the app-level fallback config
// carries a top-level hooks.postStart.agent that a compose run will silently
// drop: compose apps have no app-level container, so appLevelLifecycleConfig's
// agent command is never sent to the agent. Callers warn on it so the drop is
// visible (Stage-A ValidateJSON only warns when a services map is present, and
// a compose companion has none). nil-safe at every level.
func ComposeAppLevelAgentHookDropped(appLevelCfg *appconfig.AppConfig) bool {
	return appLevelCfg != nil &&
		appLevelCfg.Hooks != nil &&
		appLevelCfg.Hooks.PostStart != nil &&
		appLevelCfg.Hooks.PostStart.Agent != ""
}

// ComposeServiceLifecycleConfigs builds host-side lifecycle views from the
// fully merged Compose configs. Readiness/hooks may come from x-wendy or a
// companion service override, but HTTP entitlements come only from the
// matching companion services.<name> scope. Top-level companion HTTP remains
// inherited in each create config while executing once via appLevelCfg.
func ComposeServiceLifecycleConfigs(svcCfgs map[string]*appconfig.AppConfig, companion *appconfig.AppConfig) map[string]*appconfig.AppConfig {
	lifecycleCfgs := make(map[string]*appconfig.AppConfig, len(svcCfgs))
	for name, cfg := range svcCfgs {
		var serviceEntitlements []appconfig.Entitlement
		if companion != nil {
			if svc := companion.Services[name]; svc != nil {
				serviceEntitlements = svc.Entitlements
			}
		}
		lifecycleCfgs[name] = LifecycleConfig(cfg.AppID, cfg.ServiceName, cfg.Readiness, cfg.Hooks, serviceEntitlements)
	}
	return lifecycleCfgs
}
