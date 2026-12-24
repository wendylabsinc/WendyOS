package appconfig

import (
	"fmt"
	"regexp"
)

// The wendy.schema.json pattern repeats this grammar.
const (
	cdiLabelPattern  = `[A-Za-z0-9](?:[A-Za-z0-9_.-]*[A-Za-z0-9])?` // vendor and class
	cdiDevicePattern = `[A-Za-z0-9](?:[A-Za-z0-9_.:-]*[A-Za-z0-9])?`
)

var cdiNamePattern = regexp.MustCompile(`^(` + cdiLabelPattern + `/` + cdiLabelPattern + `)=(` + cdiDevicePattern + `)$`)

// ParseCDIName splits a CDI device name such as "hailo.ai/npu=hailo0" into its
// kind and device. The device may be "all".
func ParseCDIName(name string) (kind, device string, err error) {
	m := cdiNamePattern.FindStringSubmatch(name)
	if m == nil {
		return "", "", fmt.Errorf("invalid CDI device name %q: want vendor/class=device", name)
	}
	return m[1], m[2], nil
}
