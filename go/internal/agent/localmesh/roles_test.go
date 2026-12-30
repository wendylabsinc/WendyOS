package localmesh

import (
	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
	"maps"
	"testing"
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
