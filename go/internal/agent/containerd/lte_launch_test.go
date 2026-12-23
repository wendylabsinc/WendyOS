package containerd

import (
	"slices"
	"testing"
)

type grantRecorder struct {
	rechecked []string
}

func (*grantRecorder) Ensure(string, string, []string) (string, error) { return "", nil }
func (*grantRecorder) Release(string, string)                          {}
func (*grantRecorder) ReleaseApp(string)                               {}
func (g *grantRecorder) RecheckLaunches(appID string)                  { g.rechecked = append(g.rechecked, appID) }

func TestStopRechecksLTELaunches(t *testing.T) {
	const lteApp = "wendy-lte-service"
	g := &grantRecorder{}
	(&Client{systemAPISocketProvider: g}).recheckLTELaunches(lteApp)
	if !slices.Equal(g.rechecked, []string{lteApp}) {
		t.Fatalf("rechecked %v", g.rechecked)
	}
	(&Client{}).recheckLTELaunches(lteApp) // no provider: nothing to do
}
