package ipcam

import (
	"errors"
	"fmt"
	"os"
)

// ErrLoopbackNumberUnavailable means no newly created node remains and the
// requested number cannot safely be used. Dynamic allocators may try another
// number; fixed camera IDs must retain their identity and report the error.
var ErrLoopbackNumberUnavailable = errors.New("v4l2loopback device number unavailable")

// finishLoopbackAdd distinguishes a real idempotent add from hidden kernel
// reservations and fallback numbering. REMOVE takes the actual returned video
// number; the module resolves its internal allocation ID itself.
func finishLoopbackAdd(requested, actual int, addErr error, validate func() error, remove func(int) error) error {
	if addErr != nil {
		if errors.Is(addErr, os.ErrExist) {
			return validate()
		}
		return fmt.Errorf("V4L2LOOPBACK_CTL_ADD nr=%d: %w", requested, addErr)
	}
	if actual == requested {
		return nil
	}
	if err := remove(actual); err != nil {
		return fmt.Errorf("V4L2LOOPBACK_CTL_ADD nr=%d created nr=%d; cleanup failed: %w", requested, actual, err)
	}
	return fmt.Errorf("%w: requested nr=%d, kernel created nr=%d; removed the unexpected node", ErrLoopbackNumberUnavailable, requested, actual)
}

// Card labels are byte strings in the kernel ABI, limited to 31 bytes plus NUL.
func validateLoopbackIdentity(nr int, label string, caps int32, actualNR int, actualLabel string, actualCaps int32) error {
	if len(label) > 31 {
		label = label[:31]
	}
	if nr != actualNR || label != actualLabel || caps != actualCaps {
		return fmt.Errorf("%w: nr=%d belongs to another camera or capability mode", ErrLoopbackNumberUnavailable, nr)
	}
	return nil
}
