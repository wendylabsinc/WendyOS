package hostmedia

import (
	"errors"
	"testing"
)

func TestFinishUsesOnlyCurrentDrive(t *testing.T) {
	configErr, releaseErr := errors.New("config"), errors.New("release")
	for _, attached := range []bool{false, true} {
		calls := 0
		r := Finish(Drive{DevicePath: "old"}, func(d Drive) (Drive, bool, error) {
			if d.DevicePath != "old" {
				t.Fatal(d)
			}
			return Drive{DevicePath: "current"}, attached, configErr
		}, func(d Drive) error {
			calls++
			if d.DevicePath != "current" {
				t.Fatal(d)
			}
			return releaseErr
		})
		if r.ProvisionErr != configErr || attached != (r.ReleaseErr == releaseErr) || calls != map[bool]int{false: 0, true: 1}[attached] {
			t.Fatalf("calls %d, got %+v", calls, r)
		}
	}
}
