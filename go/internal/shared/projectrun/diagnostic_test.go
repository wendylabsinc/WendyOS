package projectrun

import (
	"errors"
	"fmt"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
)

func TestRunErrorClassUsesTypedCauses(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{&buildpreflight.SpaceError{}, "disk_full"},
		{buildpreflight.ErrBuildxMissing, "builder_unavailable"},
		{&projectcheck.Mismatch{Kind: projectcheck.UnsupportedEntitlement}, "project_target_mismatch"},
		{config.ErrNotLoggedIn, "auth_required"},
		{errors.New("not enough free disk space"), ""},
	} {
		err := runError{fmt.Errorf("deployment: %w", tc.cause)}
		if !errors.Is(err, tc.cause) || err.RunErrorClass() != tc.want {
			t.Fatalf("cause %v, class %q", tc.cause, err.RunErrorClass())
		}
	}
}
