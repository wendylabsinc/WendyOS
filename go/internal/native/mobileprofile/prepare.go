// Package mobileprofile prepares the private iOS container and the shared
// App Group before either native process can start its embedded broker.
package mobileprofile

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/profilevault"
	"github.com/wendylabsinc/wendy/go/internal/shared/useripc"
)

func Prepare(directory string) error {
	if err := profilevault.Prepare(directory); err != nil {
		return err
	}
	return useripc.RetireStaleLoopbackIdentities(directory)
}

// ProtectObsolete retires the private copy left behind by older iOS apps.
func ProtectObsolete(directory string) error {
	if err := profilevault.ProtectObsolete(directory); err != nil {
		return err
	}
	return useripc.RetireStaleLoopbackIdentities(directory)
}
