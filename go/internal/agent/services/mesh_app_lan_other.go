//go:build !linux

package services

import (
	"context"
	"net"
	"net/netip"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
)

func dialOnPhysicalLAN(context.Context, netip.AddrPort) (net.Conn, error) {
	return nil, meshsession.ErrNoRoute
}
