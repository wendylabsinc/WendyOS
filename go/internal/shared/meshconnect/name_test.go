package meshconnect

import (
	"context"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func TestMeshNamesUseUnexpiredCanonicalDirectoryEntries(t *testing.T) {
	const key = "mesh://00000000-0000-4000-8000-000000000001/00000000-0000-4000-8000-000000000002"
	entry := sessionbroker.OperatorTargetInfo{Name: "Camera", Selector: key, Expires: time.Now().Add(time.Hour).UnixMilli()}
	expired := entry
	expired.Expires = time.Now().Add(-time.Hour).UnixMilli()
	bad := entry
	bad.Selector = "vm:other"
	for _, tt := range []struct {
		name            string
		devices         []sessionbroker.OperatorTargetInfo
		want            string
		matched, failed bool
	}{
		{"case insensitive", []sessionbroker.OperatorTargetInfo{expired, entry}, key, true, false},
		{"expired", []sessionbroker.OperatorTargetInfo{expired}, "", false, false},
		{"cross-transport redirect", []sessionbroker.OperatorTargetInfo{bad}, "", true, true},
		{"ambiguous", []sessionbroker.OperatorTargetInfo{entry, entry}, "", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actual, matched, err := ResolveName(context.Background(), "camera", func(context.Context) (sessionbroker.OperatorDirectory, error) {
				return sessionbroker.OperatorDirectory{State: "ready", Devices: tt.devices}, nil
			})
			if matched != tt.matched || (err != nil) != tt.failed || actual != tt.want {
				t.Fatalf("got %q, matched %v, err %v", actual, matched, err)
			}
		})
	}
}
