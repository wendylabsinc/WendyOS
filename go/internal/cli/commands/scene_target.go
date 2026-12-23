package commands

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

const sceneSessionEnv = "WENDY_SCENE_SESSION"

// App ports on a scene agent belong to the entity's network namespace.
var sceneAgentNames map[string]string

func sceneAgentName(endpoint string) string { return sceneAgentNames[endpoint] }

// Resolve named MuJoCo entities before the ordinary agent or Lite transport is
// selected. An ended session must never resolve a port from its last boot.
func resolveSceneDeviceFlag() error {
	sceneAgentNames = nil
	if !strings.Contains(deviceFlag, "scene:") {
		return nil
	}
	selectors := strings.Split(deviceFlag, ",")
	var session struct {
		Status   string
		Entities map[string]struct {
			Runtime  string
			Endpoint string
		}
	}
	for i, selector := range selectors {
		name, scene := strings.CutPrefix(strings.TrimSpace(selector), "scene:")
		if !scene {
			continue
		}
		if session.Entities == nil {
			path := os.Getenv(sceneSessionEnv)
			if path == "" {
				return fmt.Errorf("set %s to the running scene's session.json (source the env.sh printed by the scene)", sceneSessionEnv)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read scene session: %w", err)
			}
			if err := json.Unmarshal(raw, &session); err != nil {
				return fmt.Errorf("read scene session: %w", err)
			}
			if session.Status != "ready" {
				return fmt.Errorf("scene session %s is %q; start the scene and use its active session", path, session.Status)
			}
		}
		entity, ok := session.Entities[name]
		if !ok {
			return fmt.Errorf("scene session has no entity %q", name)
		}
		addr, err := netip.ParseAddrPort(entity.Endpoint)
		if err != nil || addr.Addr().String() != "127.0.0.1" || addr.Port() == 0 {
			return fmt.Errorf("scene entity %q has an invalid loopback endpoint", name)
		}
		switch entity.Runtime {
		case "wendy-agent":
			selectors[i] = addr.String()
			if sceneAgentNames == nil {
				sceneAgentNames = make(map[string]string)
			}
			sceneAgentNames[selectors[i]] = name
		case "wendy-lite":
			selectors[i] = "sim-uart:" + addr.String()
		default:
			return fmt.Errorf("scene entity %q has unknown runtime %q", name, entity.Runtime)
		}
	}
	resolved := strings.Join(selectors, ",")
	if deviceChosenByEnv() {
		deviceFlagFromEnv = resolved
	}
	deviceFlag = resolved
	return nil
}
