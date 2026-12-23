package commands

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
)

func TestLTEKeptIsScopedToTheAccountAndDevice(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	auth := &config.AuthConfig{CloudGRPC: "cloud.test", OAuthIssuer: "https://auth.test"}
	if err := withLTEKept(auth, "alice", "device", func(kept map[string]registrycrypto.LTEKept) error {
		kept["intent"] = registrycrypto.LTEKept{IntentID: "intent", Sequence: 5, PayloadSHA256: "digest"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		account, device string
		want            uint64
	}{{"alice", "device", 5}, {"alice", "other-device", 0}, {"bob", "device", 0}} {
		if err := withLTEKept(auth, tc.account, tc.device, func(kept map[string]registrycrypto.LTEKept) error {
			if got := kept["intent"].Sequence; got != tc.want {
				t.Errorf("%s on %s kept sequence %d, want %d", tc.account, tc.device, got, tc.want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
