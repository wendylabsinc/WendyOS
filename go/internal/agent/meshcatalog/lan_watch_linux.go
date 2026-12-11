//go:build linux

package meshcatalog

import (
	"context"
	"errors"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Subscribe before taking the initial snapshot. Events invalidate that
// snapshot rather than mutating it, so a burst or receive overflow can be
// handled by re-reading the current interface state once.
func watchLANInterfaces(ctx context.Context) (<-chan error, error) {
	socket, err := nl.Subscribe(unix.NETLINK_ROUTE,
		unix.RTNLGRP_LINK, unix.RTNLGRP_IPV4_IFADDR, unix.RTNLGRP_IPV6_IFADDR)
	if err != nil {
		return nil, err
	}
	updates := make(chan error, 1)
	stop := context.AfterFunc(ctx, socket.Close)
	go func() {
		defer close(updates)
		defer socket.Close()
		defer stop()
		for ctx.Err() == nil {
			_, sender, err := socket.Receive()
			switch {
			case errors.Is(err, unix.EINTR):
				continue
			case err != nil && !errors.Is(err, unix.ENOBUFS):
				select {
				case updates <- err:
				case <-ctx.Done():
				}
				return
			case err == nil && sender.Pid != 0:
				continue
			}
			select {
			case updates <- nil:
			default:
			}
		}
	}()
	return updates, nil
}
