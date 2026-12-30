package localmesh

import (
	"maps"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
)

func TestRoleProjection(t *testing.T) {
	m := Manifest{Roles: RoleSet{"example.worker.v1": 0, "example.second": 45}}
	b, err := netwire.Marshal(m.Roles)
	if err != nil || !maps.Equal(projectRoles(b), m.Roles) {
		t.Fatal(err)
	}
	c := cloneManifest(m)
	delete(c.Roles, "example.second")
	if len(m.Roles) != 2 {
		t.Fatal("role set aliased")
	}
	for _, v := range []any{map[string]any{"invalid name": 3}, map[string]any{"a": nil}, map[string]any{"a": -1}} {
		raw, _ := netwire.Marshal(v)
		if projectRoles(raw) != nil {
			t.Fatal(v)
		}
	}
}

func TestSignedRoleReplacement(t *testing.T) {
	dir, chain, key, device, now := directoryFixture(t)
	m := routeManifest(device, now)
	for _, roles := range []RoleSet{{"example.worker.v1": 0}, {"example.worker.v1": 42}, nil} {
		m.Revision++
		m.Roles = roles
		signed, err := SignManifest(m, chain, key, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dir.Accept(signed, now); err != nil {
			t.Fatal(err)
		}
		view := dir.Snapshot(now)
		if len(view) != 1 || !maps.Equal(view[0].Roles, roles) || !dir.RouteAuthorizations(now)[*m.Route] {
			t.Fatalf("role update changed route or state: %+v", view)
		}
		delete(view[0].Roles, "example.worker.v1")
		if !maps.Equal(dir.Snapshot(now)[0].Roles, roles) {
			t.Fatal("mutable role projection")
		}
	}
}
