//go:build darwin || linux || windows

package commands

import (
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Hold a refresh in progress while the command starts. Waiting for the shared
// lock must precede both the decision about what to edit and the write.
func TestAuthContextEditsWaitForRefresh(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		command                                     func() *cobra.Command
		args                                        []string
		initial, wantCurrent, wantFirst, wantSecond string
	}{
		{"rename current", newAuthRenameCmd, []string{"new"}, "first", "new", "first", "new"},
		{"rename explicit", newAuthRenameCmd, []string{"first", "new"}, "first", "second", "new", "second"},
		{"clear", newAuthDefaultCmd, []string{"--clear"}, "first", "", "first", "second"},
		{"repair obsolete selection", newAuthDefaultCmd, []string{}, "missing", "second", "first", "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			load := seedConfig(t, &config.Config{
				CurrentContext: tc.initial,
				Auth:           []config.AuthConfig{{Name: "first"}, {Name: "second"}},
			})
			cmd := tc.command()
			cmd.SetArgs(tc.args)
			synctest.Test(t, func(t *testing.T) {
				done := make(chan error, 1)
				err := config.Update(func(cfg *config.Config) (bool, error) {
					cfg.CurrentContext = "second"
					cfg.Auth[1].OAuthExpiresAt = "2030-01-01T00:00:00Z"
					go func() { done <- cmd.Execute() }()
					synctest.Wait()
					if len(done) > 0 {
						t.Error("command completed while the refresh held the config lock")
					}
					return true, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
			cfg := load()
			if len(cfg.Auth) != 2 || cfg.Auth[1].OAuthExpiresAt != "2030-01-01T00:00:00Z" {
				t.Fatal("edit did not preserve the refreshed session")
			}
			if cfg.CurrentContext != tc.wantCurrent || cfg.Auth[0].Name != tc.wantFirst || cfg.Auth[1].Name != tc.wantSecond {
				t.Fatal("wrong context names or selection after the edit")
			}
		})
	}
}
