package containerd

import (
	"context"
	"fmt"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestDeployEntitlementsByCallerRole(t *testing.T) {
	bg := context.Background()
	as := func(r trustedkeys.Role) context.Context { return trustedkeys.WithCallerRole(bg, r) }
	for _, c := range []struct {
		name string
		ctx  context.Context
		ent  string
		ok   bool
	}{
		{"unkeyed container-root", bg, appconfig.EntitlementContainerRoot, false},
		{"keyless container-root", as(trustedkeys.RoleNone), appconfig.EntitlementContainerRoot, false},
		{"operator container-root", as(trustedkeys.RoleOperator), appconfig.EntitlementContainerRoot, false},
		{"owner container-root", as(trustedkeys.RoleOwner), appconfig.EntitlementContainerRoot, true},
		{"keyless admin", as(trustedkeys.RoleNone), appconfig.EntitlementAdmin, false},
		{"keyless build", as(trustedkeys.RoleNone), appconfig.EntitlementBuild, false},
		{"keyless gpu", as(trustedkeys.RoleNone), appconfig.EntitlementGPU, true},
		{"operator admin", as(trustedkeys.RoleOperator), appconfig.EntitlementAdmin, true},
		{"operator build", as(trustedkeys.RoleOperator), appconfig.EntitlementBuild, false},
		{"owner build", as(trustedkeys.RoleOwner), appconfig.EntitlementBuild, true},
		{"open or enrolled build", bg, appconfig.EntitlementBuild, true},
	} {
		cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: c.ent}}}
		if err := entitlementRoleError(c.ctx, cfg); (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want allowed=%v", c.name, err, c.ok)
		}
	}
}

// Exec and attach run with the app's privileges, so they need the role that
// could have deployed its entitlements, read back from its labels.
func TestExecAndAttachNeedTheRoleTheAppsEntitlementsNeed(t *testing.T) {
	bg := context.Background()
	as := func(r trustedkeys.Role) context.Context { return trustedkeys.WithCallerRole(bg, r) }
	build := retirementContainerForTest{id: "app", labels: wendyLabels("app", "", "1", nil,
		[]appconfig.Entitlement{{Type: appconfig.EntitlementBuild}}, "", nil)}
	for _, c := range []struct {
		name string
		ctx  context.Context
		ok   bool
	}{
		{"keyless", as(trustedkeys.RoleNone), false},
		{"operator", as(trustedkeys.RoleOperator), false},
		{"owner", as(trustedkeys.RoleOwner), true},
		{"open or enrolled", bg, true},
	} {
		if err := roleMayDrive(c.ctx, build); (err == nil) != c.ok {
			t.Errorf("%s into a build app: err=%v, want allowed=%v", c.name, err, c.ok)
		}
	}
	root := retirementContainerForTest{id: "root", labels: wendyLabels("root", "", "1", nil,
		[]appconfig.Entitlement{{Type: appconfig.EntitlementContainerRoot}}, "", nil)}
	for _, ctx := range []context.Context{bg, as(trustedkeys.RoleNone), as(trustedkeys.RoleOperator)} {
		if err := roleMayDrive(ctx, root); err == nil {
			t.Error("drove a container-root app without its owner")
		}
	}
	if err := roleMayDrive(as(trustedkeys.RoleOwner), root); err != nil {
		t.Errorf("owner into container-root: %v", err)
	}
	plain := retirementContainerForTest{id: "app", labels: wendyLabels("app", "", "1", nil, nil, "", nil)}
	if err := roleMayDrive(as(trustedkeys.RoleOperator), plain); err != nil {
		t.Errorf("operator into a plain app: %v", err)
	}
}

// A push that re-points the image an app was made from runs on the app's
// next restart with the app's entitlements, so it needs the role that could
// have deployed them.
func TestPushOverAnAppNeedsTheRoleItsEntitlementsNeed(t *testing.T) {
	bg := context.Background()
	as := func(r trustedkeys.Role) context.Context { return trustedkeys.WithCallerRole(bg, r) }
	app := func(ent string) []containerd.Container {
		var ents []appconfig.Entitlement
		if ent != "" {
			ents = []appconfig.Entitlement{{Type: ent}}
		}
		return []containerd.Container{retirementContainerForTest{id: "app", labels: wendyLabels("app", "", "1", nil, ents, "", nil)}}
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		ent  string
		ok   bool
	}{
		{"operator over container-root", as(trustedkeys.RoleOperator), appconfig.EntitlementContainerRoot, false},
		{"owner over container-root", as(trustedkeys.RoleOwner), appconfig.EntitlementContainerRoot, true},
		{"keyless over admin", as(trustedkeys.RoleNone), appconfig.EntitlementAdmin, false},
		{"keyless over plain", as(trustedkeys.RoleNone), "", true},
		{"keyless over gpu", as(trustedkeys.RoleNone), appconfig.EntitlementGPU, true},
		{"operator over build", as(trustedkeys.RoleOperator), appconfig.EntitlementBuild, false},
		{"owner over admin", as(trustedkeys.RoleOwner), appconfig.EntitlementAdmin, true},
		{"owner over build", as(trustedkeys.RoleOwner), appconfig.EntitlementBuild, true},
	} {
		if err := imageReplaceError(c.ctx, app(c.ent)); (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want allowed=%v", c.name, err, c.ok)
		}
	}
	// Open and Enrolled devices carry no role and look nothing up.
	if err := ImageReplaceError(bg, nil, "localhost/app:latest"); err != nil {
		t.Errorf("open or enrolled: %v", err)
	}
}

// fakeLister answers containerd's exact-match image filter the way containerd
// does: only the name a container recorded matches.
type fakeLister struct {
	image string
	ctrs  []containerd.Container
}

func (f fakeLister) Containers(_ context.Context, filters ...string) ([]containerd.Container, error) {
	if len(filters) == 1 && filters[0] == fmt.Sprintf("image==%q", f.image) {
		return f.ctrs, nil
	}
	return nil, nil
}

// Containers record the normalized image name, so every spelling of that
// reference must find the app. The CLI sends "<appid>:latest".
func TestPushOverAnAppMatchesEverySpellingOfItsImage(t *testing.T) {
	keyless := trustedkeys.WithCallerRole(context.Background(), trustedkeys.RoleNone)
	admin := []containerd.Container{retirementContainerForTest{id: "cam", labels: wendyLabels("cam", "", "1", nil,
		[]appconfig.Entitlement{{Type: appconfig.EntitlementAdmin}}, "", nil)}}
	for stored, spellings := range map[string][]string{
		"docker.io/library/cam:latest": {"cam", "cam:latest", " cam:latest", "docker.io/cam:latest", "docker.io/library/cam:latest", "index.docker.io/library/cam"},
		"localhost:5000/cam:latest":    {"localhost:5000/cam", "localhost:5000/cam:latest"},
	} {
		for _, name := range spellings {
			if err := ImageReplaceError(keyless, fakeLister{image: stored, ctrs: admin}, name); err == nil {
				t.Errorf("keyless push to %q over an admin app stored as %q: allowed, want refused", name, stored)
			}
		}
	}
	err := ImageReplaceError(keyless, fakeLister{image: "docker.io/library/cam:latest", ctrs: admin}, "cam:latest")
	const want = "app cam has the admin entitlement, so only the operator key can update it; ask the device owner to deploy it, or use another app name"
	if st := status.Convert(err); st.Code() != codes.PermissionDenied || st.Message() != want {
		t.Errorf("refusal: code=%v message=%q, want PermissionDenied %q", st.Code(), st.Message(), want)
	}
}
