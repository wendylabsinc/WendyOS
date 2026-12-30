package commands

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/datagram"
)

func newCloudPingCmd() *cobra.Command {
	var cloudGRPC, deviceName, brokerURL string
	var count int
	var interval time.Duration

	cmd := &cobra.Command{
		Use:   "ping [--device <name>]",
		Short: "Ping a cloud-enrolled device through the tunnel broker",
		Long:  "Measures agent round-trip time through Wendy Cloud. PKI sessions use the agent version RPC over an authorized tunnel; legacy sessions use datagram echoes. A reply proves the device's agent is up and measures true end-to-end round-trip time. No ICMP sockets or privileges are involved.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cloudPingCommandFn(cmd.Context(), cloudGRPC, effectiveDeviceName(deviceName), brokerURL, count, interval)
		},
	}
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint (optional when a default session is set via 'wendy auth use')")
	cmd.Flags().StringVar(&deviceName, "device", "", "Device name (skips interactive picker)")
	cmd.Flags().StringVar(&brokerURL, "broker-url", os.Getenv("WENDY_BROKER_URL"), "Tunnel broker host:port")
	cmd.Flags().IntVarP(&count, "count", "c", 0, "Stop after this many echoes (0 = until Ctrl+C)")
	cmd.Flags().DurationVarP(&interval, "interval", "i", time.Second, "Time between echoes")
	return cmd
}

// cloudPingCommandFn is a seam over cloudPingCommand for tests that need to
// observe the device name `wendy cloud ping`'s RunE resolves — pickAuthEntry
// and pickCloudDiscoveryDevice below need real config and network access, so a
// test cannot reach past them without one.
var cloudPingCommandFn = cloudPingCommand

func cloudPingCommand(ctx context.Context, cloudGRPC, deviceName, brokerURL string, count int, interval time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if count < 0 {
		return fmt.Errorf("count must be >= 0")
	}
	if interval <= 0 {
		return fmt.Errorf("interval must be > 0")
	}
	auth, err := pickAuthEntry(cloudGRPC)
	if err != nil {
		return err
	}
	asset, err := pickCloudDiscoveryDevice(ctx, auth, deviceName, brokerURL)
	if err != nil {
		return err
	}
	var session datagram.PingSession
	if asset.v2 != nil {
		conn, err := asset.connect(ctx, auth, brokerURL)
		if err != nil {
			return err
		}
		defer conn.Close()
		session = datagram.Agent(ctx, conn)
		cliLogln("PING %s (asset %s) via Wendy Cloud agent RPC", asset.GetName(), asset.key)
	} else {
		brokerConn, err := clouddefaults.DialBroker(auth, brokerURL)
		if err != nil {
			return err
		}
		defer brokerConn.Close()
		datagrams, err := cloudtransport.OpenLegacyDatagram(ctx, brokerConn, auth, asset.legacy.GetId())
		if err != nil {
			return datagram.OpenError(err, asset.GetName())
		}
		defer datagrams.Close()
		session = datagrams
		cliLogln("PING %s (asset %s) via Wendy Cloud", asset.GetName(), asset.key)
	}

	stats := datagram.Ping(ctx, session, asset.GetName(), count, interval, os.Stdout)

	loss := 0.0
	if stats.Sent > 0 {
		loss = 100 * float64(stats.Sent-stats.Received) / float64(stats.Sent)
	}
	cliLogln("--- %s ping statistics ---", asset.GetName())
	cliLogln("%d sent, %d received, %.0f%% loss", stats.Sent, stats.Received, loss)
	if stats.Received > 0 {
		cliLogln("rtt min/avg/max = %s/%s/%s", stats.Min.Round(time.Microsecond),
			stats.Avg.Round(time.Microsecond), stats.Max.Round(time.Microsecond))
	}
	if stats.Received == 0 && stats.Err != nil {
		return datagram.OpenError(stats.Err, asset.GetName())
	}
	if stats.Received == 0 && stats.Sent > 0 {
		if stats.Err != nil {
			// A genuine transport error (PermissionDenied, Unauthenticated,
			// mesh-disabled, ...) ended the recv loop — surface it instead of
			// the generic hint. datagram.OpenError still folds
			// DeadlineExceeded/Unavailable into that same hint.
			return datagram.OpenError(stats.Err, asset.GetName())
		}
		return fmt.Errorf("no replies from %s: the device may be offline or need a WendyOS update for ping support", asset.GetName())
	}
	return nil
}
