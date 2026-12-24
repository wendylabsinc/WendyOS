package simulator

import (
	"io"
	"testing"
)

func TestDesktopSimulatorControlsMatchRuntimeProtocols(t *testing.T) {
	for _, profile := range []string{"go2", "g1", "so101", "rosmaster-r2"} {
		for _, action := range []string{"pause", "resume", "reset"} {
			t.Run(profile+"/"+action, func(t *testing.T) {
				path, body := control(profile, "/api/"+action)
				if (profile == "so101" || profile == "rosmaster-r2") && action != "reset" {
					if path != "/api/pause" || body == nil {
						t.Fatal("missing pause body")
					}
					data, err := io.ReadAll(body)
					if err != nil {
						t.Fatal(err)
					}
					want := `{"paused":true}`
					if action == "resume" {
						want = `{"paused":false}`
					}
					if string(data) != want {
						t.Fatalf("got %s, want %s", data, want)
					}
				} else if path != "/api/"+action || body != nil {
					t.Fatal("changed Unitree/reset protocol")
				}
			})
		}
	}
}
