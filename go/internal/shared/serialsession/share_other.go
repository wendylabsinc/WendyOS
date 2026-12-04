//go:build !linux

package serialsession

import "net"

func systemDirectory(port, name string) (string, bool, error) { return "", false, nil }
func shareEndpoint(port, path string) error                   { return nil }

func guardEndpoint(l net.Listener, _ string) (net.Listener, error) { return l, nil }
