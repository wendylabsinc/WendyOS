package hostdiag_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/hostdiag"
)

func TestIndependentReport(t *testing.T) {
	const private = "private-project"
	p := hostdiag.DefaultProbes(func(context.Context, string) (*hostdiag.Project, error) { return nil, errors.New(private) })
	p.HomeDir = func() (string, error) { return t.TempDir(), nil }
	p.Getenv = func(string) string { return "" }
	p.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	p.Firmware = func(hostdiag.Arch, string, string) error { return os.ErrNotExist }
	p.Probe = func(context.Context, string) hostdiag.TargetEvidence {
		t.Error("unexpected network probe")
		return hostdiag.TargetEvidence{}
	}
	r := hostdiag.Collect(t.Context(), p, private, "cloud:private-asset")
	raw, err := json.Marshal(r)
	if err != nil || r.OK || strings.Contains(string(raw), "private-") || !strings.Contains(string(raw), "project_check_incomplete") {
		t.Fatalf("%s: %v", raw, err)
	}
}
