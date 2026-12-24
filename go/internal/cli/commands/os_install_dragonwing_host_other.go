//go:build !windows

package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/qdl"

func prepareDragonwingHost(qdl.DeviceInfo) error { return nil }
