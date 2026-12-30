package meshconnect

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// Directory bounds an automatic lookup even on an unavailable network.
func Directory(parent context.Context, read func(context.Context) (sessionbroker.OperatorDirectory, error)) sessionbroker.OperatorDirectory {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	snapshot, _ := read(ctx)
	if snapshot.State == "" {
		snapshot.State = "not-connected"
	}
	return snapshot
}

// ResolveName resolves a bare name only against unexpired directory entries.
// A matched entry can select only its canonical mesh identity. Never dispatch
// other selector types from a directory record or recurse on untrusted names.
func ResolveName(ctx context.Context, name string, read func(context.Context) (sessionbroker.OperatorDirectory, error)) (string, bool, error) {
	if name == "" || strings.ContainsAny(name, "./:[") {
		return "", false, nil
	}
	snapshot := Directory(ctx, read)
	if snapshot.State != "ready" {
		return "", false, nil
	}
	var match *sessionbroker.OperatorTargetInfo
	now := time.Now()
	for i := range snapshot.Devices {
		d := &snapshot.Devices[i]
		if clockskew.Passed(time.UnixMilli(d.Expires), now) {
			continue
		}
		if d.Device != name && !strings.EqualFold(d.Name, name) {
			continue
		}
		if match != nil {
			return "", true, fmt.Errorf("mesh name %q is ambiguous; select the canonical mesh://tenant/device identity", name)
		}
		match = d
	}
	if match == nil {
		return "", false, nil
	}
	if _, matched, err := sessionbroker.ParseMeshSelector(match.Selector); err != nil || !matched {
		return "", true, fmt.Errorf("invalid mesh identity for %q", name)
	}
	return match.Selector, true, nil
}
