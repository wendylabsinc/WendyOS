package commands

import (
	"context"
	"reflect"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
)

func TestDesktopLoginMatchesInteractiveCLI(t *testing.T) {
	original := performOIDCLoginFn
	t.Cleanup(func() { performOIDCLoginFn = original })
	t.Setenv(serviceAccountKeyEnv, "")
	for _, development := range []bool{false, true} {
		var cli oidcLoginOptions
		performOIDCLoginFn = func(_ context.Context, opts oidcLoginOptions) error { cli = opts; return nil }
		cmd := newAuthLoginCmd()
		args := []string{}
		if development {
			args = append(args, "--development")
		}
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := browserlogin.Defaults(development); !reflect.DeepEqual(got, cli) || got.ClientID == "" {
			t.Fatalf("desktop options %+v differ from interactive CLI %+v", got, cli)
		}
	}
	t.Setenv(serviceAccountKeyEnv, "invalid-key-for-scripts")
	if err := browserlogin.Interactive(t.Context(), false, nil); err == nil || err.Error() != "browser sign-in needs a URL handler" {
		t.Fatalf("expected missing browser handler, got %v", err)
	}
}
