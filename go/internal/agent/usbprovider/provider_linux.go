// Package usbprovider maintains authenticated device-role links to native
// Wendy Lite relays discovered on this Linux host.
package usbprovider

import (
	"context"
	"net"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteusb"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func Run(ctx context.Context, node *localmesh.Node, status func(localmesh.CarrierStatus)) error {
	status(localmesh.CarrierStatus{Ready: true})
	liteusb.Run(ctx, node.Credentials.Device, func(ctx context.Context, _ string, peer meshid.Device, stream net.Conn) error {
		return node.AttachLiteUSB(localmesh.WithLinkAttachmentReceiver(ctx, func(_ babel.LinkID) {
			liteusb.MarkAdmitted(ctx)
			status(localmesh.CarrierStatus{Ready: true})
		}), peer, stream)
	}, liteusb.Options{}, func(err error) { status(localmesh.CarrierStatus{Ready: true, Detail: err.Error()}) })
	return ctx.Err()
}
