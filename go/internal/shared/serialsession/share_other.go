//go:build !linux

package serialsession

import (
	"net"
	"os"
)

func (l *Lease) WatchParkedBoard() (func() bool, error) { return l.ProbeChange() }

func tryHostReservation(Board) (*os.File, bool, error) { return nil, true, nil }

func systemDirectory(port, name string) (string, bool, error) { return "", false, nil }
func shareEndpoint(port, path string) error                   { return nil }

func guardEndpoint(l net.Listener, _ string) (net.Listener, error) { return l, nil }
