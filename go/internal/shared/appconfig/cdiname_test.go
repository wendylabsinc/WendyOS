package appconfig

import (
	"strings"
	"testing"
)

func TestParseCDIName(t *testing.T) {
	for _, tc := range []struct{ name, kind, device string }{
		{"hailo.ai/npu=hailo0", "hailo.ai/npu", "hailo0"},
		{"wendy.sh/test=all", "wendy.sh/test", "all"},
		{"v/c=0000:01:00.0", "v/c", "0000:01:00.0"},
	} {
		kind, device, err := ParseCDIName(tc.name)
		if err != nil || kind != tc.kind || device != tc.device {
			t.Errorf("ParseCDIName(%q) = %q, %q, %v; want %q, %q", tc.name, kind, device, err, tc.kind, tc.device)
		}
	}
	for _, name := range []string{"", "hailo0", "hailo.ai=x", "hailo.ai/npu=", "a/b=c=d", "-x/y=z", "a/b/c=d", "a/b=c,d", "a/b=c\n", "../b=c", "a/..=c"} {
		if _, _, err := ParseCDIName(name); err == nil {
			t.Errorf("ParseCDIName(%q) succeeded, want error", name)
		}
	}
}

func TestSchema_CDINamePatternMatchesValidation(t *testing.T) {
	if pattern := cdiNamePattern.String(); !strings.Contains(SchemaJSON, `"`+pattern+`"`) {
		t.Errorf("wendy.schema.json does not have the pattern %s", pattern)
	}
}
