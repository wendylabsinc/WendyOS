package commands

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func cloudLiteAppForward(ctx context.Context, auth *config.AuthConfig, device cloudDiscoveryDevice, localPort, remotePort uint32) error {
	selected, err := cloudLiteSelectedDevice(auth, device.v2, "")
	if err != nil {
		return err
	}
	defer selected.Close()
	// The same provider owns the grant, operator certificate and device trust
	// used for Lite management/cameras. Do not copy or weaken that handshake.
	client, err := (&providers.MicroWendyProvider{}).ConnectSensorLinkContext(ctx, *selected.External)
	if err != nil {
		return err
	}
	defer client.Close()
	probe, cancel := context.WithTimeout(ctx, 6*time.Second)
	forward, err := client.OpenAppForwarder(probe)
	cancel()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", localPort))
	if err != nil {
		return err
	}
	defer listener.Close()
	owner, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-client.Done():
			stop()
		case <-owner.Done():
		}
	}()
	cliSuccess("Forwarding %s → %s:%d (via cloud, Wendy Lite)", listener.Addr(), device.GetName(), remotePort)
	cliLogln("Open http://%s in your browser. Press Ctrl+C to stop.", listener.Addr())
	// Reuse the bounded app forwarding accept/copy/half-close loop. The Lite
	// protocol admits four flows, even if the listener accepts up to eight.
	err = serveMeshForward(owner, listener, func(dialContext context.Context) (net.Conn, error) {
		conn, err := forward.Dial(dialContext, uint16(remotePort))
		if err != nil {
			cliLogln("Lite app connection failed: %v", err)
		}
		return conn, err
	})
	if ctx.Err() == nil && owner.Err() != nil {
		return fmt.Errorf("Wendy Lite Cloud connection ended; run the tunnel command again")
	}
	return err
}
