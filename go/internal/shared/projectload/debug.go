package projectload

import (
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"gopkg.in/yaml.v3"
)

// CheckDebugpy checks the Python dependencies declared by all Stagefile
// variants. For opaque Dockerfiles the host cannot inspect installed packages.
func CheckDebugpy(cwd string, appCfg *appconfig.AppConfig) error {
	if appCfg == nil || appCfg.Language != "python" {
		return nil
	}

	root, err := os.OpenRoot(cwd)
	if err != nil {
		return err
	}
	defer root.Close()
	var reqFiles []string
	seen := map[string]bool{}
	for _, source := range stagefile.SourceNames(cwd) {
		data, err := root.ReadFile(source)
		if err != nil {
			continue
		}

		var parsed struct {
			Stages []struct {
				Install struct {
					Pip struct {
						Requirements string `yaml:"requirements"`
					} `yaml:"pip"`
				} `yaml:"install"`
			} `yaml:"stages"`
		}
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			// Malformed Stagefile: let the normal build path surface the real
			// parse error instead of failing here on an unrelated check.
			continue
		}

		for _, stage := range parsed.Stages {
			req := strings.TrimSpace(stage.Install.Pip.Requirements)
			if req == "" || seen[req] {
				continue
			}
			seen[req] = true
			reqFiles = append(reqFiles, req)
		}
	}
	if len(reqFiles) == 0 {
		return nil
	}

	for _, req := range reqFiles {
		content, err := root.ReadFile(req)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "debugpy") {
				return nil
			}
		}
	}

	return fmt.Errorf(`--debug requires debugpy in the image: add "debugpy" to requirements.txt, or run without --debug`)
}

// ApplyDebugHostNetworking makes the in-memory manifest reachable by a debugger.
func ApplyDebugHostNetworking(appCfg *appconfig.AppConfig) {
	appCfg.Debug = true
	// A service's container gets the app's entitlements and its own, so its
	// own network entries move to the host network too.
	for _, svc := range appCfg.Services {
		if svc == nil {
			continue
		}
		for i, e := range svc.Entitlements {
			if e.Type == appconfig.EntitlementNetwork {
				debugHostNetwork(&svc.Entitlements[i])
			}
		}
	}
	for i, e := range appCfg.Entitlements {
		if e.Type == appconfig.EntitlementNetwork {
			debugHostNetwork(&appCfg.Entitlements[i])
			return
		}
	}
	appCfg.Entitlements = append(appCfg.Entitlements, appconfig.Entitlement{
		Type: appconfig.EntitlementNetwork,
		Mode: "host",
	})
}

func debugHostNetwork(e *appconfig.Entitlement) {
	e.Mode = "host"
	e.Internet = nil
	e.ServiceCIDR = ""
}
