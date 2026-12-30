package localmesh

import (
	"context"
	"errors"
	"maps"
	"regexp"

	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
)

// RoleSet contains local offers. A nonzero value identifies the ready run.
type RoleSet map[string]uint64

const MaxRoles = 8

var validRole = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,47}$")

func ValidRole(name string) bool { return validRole.MatchString(name) }
func (r RoleSet) valid() bool {
	if len(r) > MaxRoles {
		return false
	}
	for name := range r {
		if !ValidRole(name) {
			return false
		}
	}
	return true
}

// Optional metadata with unknown semantics must not invalidate routing.
func projectRoles(b netwire.RawMessage) RoleSet {
	var raw map[string]netwire.RawMessage
	if len(b) == 0 || b[0]>>5 != 5 || netwire.Unmarshal(b, &raw) != nil || len(raw) == 0 || len(raw) > MaxRoles {
		return nil
	}
	roles := make(RoleSet, len(raw))
	for name, num := range raw {
		var run uint64
		if !ValidRole(name) || len(num) == 0 || num[0]>>5 != 0 || netwire.Unmarshal(num, &run) != nil {
			return nil
		}
		roles[name] = run
	}
	return roles
}

func (n *Node) ReplaceRoles(ctx context.Context, roles RoleSet) error {
	if n.Credentials.Device.IsOperator() || !roles.valid() {
		return errors.New("invalid device role set")
	}
	next := maps.Clone(roles)
	return n.request(ctx, nodeEvent{roles: &next})
}
