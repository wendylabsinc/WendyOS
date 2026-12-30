//go:build (darwin || linux) && !ios && !android

package qdl

import (
	"errors"
	"testing"
)

func TestEDLRequiresSameSoleDeviceAfterConfirmation(t *testing.T) {
	want := DeviceInfo{Serial: "A123", Bus: 1, Address: 2, CID: "04"}
	scanErr := errors.New("incomplete enumeration")
	for _, tc := range []struct {
		name    string
		devices []DeviceInfo
		err     error
	}{
		{"disconnected", nil, nil},
		{"additional device", []DeviceInfo{want, want}, nil},
		{"incomplete scan", []DeviceInfo{want}, scanErr},
		{"moved", []DeviceInfo{{Serial: "A123", Bus: 1, Address: 3, CID: "04"}}, nil},
		{"replaced", []DeviceInfo{{Serial: "B123", Bus: 1, Address: 2, CID: "04"}}, nil},
		{"different family", []DeviceInfo{{Serial: "A123", Bus: 1, Address: 2, CID: "05"}}, nil},
	} {
		if err := checkOnlyTarget(want, tc.devices, tc.err); err == nil {
			t.Errorf("accepted %s", tc.name)
		}
	}
	if err := checkOnlyTarget(want, []DeviceInfo{want}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenOnly(DeviceInfo{}); err == nil {
		t.Fatal("accepted an empty identity")
	}
}
