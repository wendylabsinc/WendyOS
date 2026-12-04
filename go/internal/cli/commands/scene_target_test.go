package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSceneTargetsUseOnlyTheActiveSession(t *testing.T) {
	restoreDeviceGlobals(t)
	t.Cleanup(func() { sceneAgentNames = nil })
	path := filepath.Join(t.TempDir(), "session.json")
	t.Setenv(sceneSessionEnv, path)
	session := `{"status":"ready","entities":{
		"go2":{"runtime":"wendy-agent","endpoint":"127.0.0.1:42001"},
		"tag":{"runtime":"wendy-lite","endpoint":"127.0.0.1:42002"}
	}}`
	for _, tc := range []struct{ receipt, device, want, errorText string }{
		{session, "scene:go2", "127.0.0.1:42001", ""},
		{session, "scene:tag", "sim-uart:127.0.0.1:42002", ""},
		{session, "scene:go2,192.0.2.1", "127.0.0.1:42001,192.0.2.1", ""},
		{session, "scene:missing", "", "no entity"},
		{strings.Replace(session, "ready", "stopped", 1), "scene:go2", "", "stopped"},
		{strings.Replace(session, "127.0.0.1:42001", "192.0.2.1:50051", 1), "scene:go2", "", "loopback"},
		{strings.Replace(session, "42001", "0", 1), "scene:go2", "", "loopback"},
		{strings.Replace(session, "wendy-agent", "unknown", 1), "scene:go2", "", "unknown runtime"},
	} {
		if err := os.WriteFile(path, []byte(tc.receipt), 0600); err != nil {
			t.Fatal(err)
		}
		deviceFlag = tc.device
		err := resolveSceneDeviceFlag()
		if tc.errorText != "" {
			if err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("%s: got error %v, want %q", tc.device, err, tc.errorText)
			}
			continue
		}
		if err != nil || deviceFlag != tc.want {
			t.Fatalf("%s: resolved %q, %v; want %q", tc.device, deviceFlag, err, tc.want)
		}
		wantAgent := strings.Contains(tc.device, "scene:go2")
		if (sceneAgentName("127.0.0.1:42001") == "go2") != wantAgent {
			t.Fatalf("%s: unexpected scene agent mapping: %v", tc.device, sceneAgentNames)
		}
	}

	t.Setenv(sceneSessionEnv, "")
	deviceFlag = "scene:go2"
	if err := resolveSceneDeviceFlag(); err == nil || !strings.Contains(err.Error(), sceneSessionEnv) {
		t.Fatalf("missing session: %v", err)
	}
}
