package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/ros2inspection"
)

func newROS2LidarCmd() *cobra.Command {
	group := &cobra.Command{Use: "lidar", Short: "Sample ROS 2 LiDAR geometry"}
	opts := ros2inspection.DefaultLidarOptions()
	var domain int32
	var scope string
	sample := &cobra.Command{
		Use: "sample <topic>", Short: "Print bounded LiDAR summaries and XYZ samples as JSON lines",
		Long: `Decode PointCloud2 or LaserScan on the device. Return point counts,
range sectors and bounded XYZ samples. Source timestamps and frames are retained.
Use ros2 bag record for full-resolution SLAM data. Missing data or TF is unknown.
The default scope follows the running app; --scope host requires --domain.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Topic = args[0]
			if err := opts.Validate(); err != nil {
				return err
			}
			if scope != ros2inspection.AppScope && scope != ros2inspection.HostScope {
				return fmt.Errorf("scope must be app or host")
			}
			if scope == ros2inspection.HostScope && domain < 0 {
				return fmt.Errorf("host inspection requires --domain in 0..232")
			}
			if domain < -1 || domain > 232 {
				return fmt.Errorf("domain must be in 0..232")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(opts.DurationSeconds)*time.Second)
			defer cancel()
			client, err := newROS2Client(ctx)
			if err != nil {
				return err
			}
			defer client.Close()
			stream, err := ros2inspection.OpenLidar(ctx, client.client, scope, ros2DomainPtr(domain), opts)
			if err != nil {
				return ros2RPCError(err)
			}
			return drainLidarSamples(stream, scope, opts, cmd.OutOrStdout())
		},
	}
	ros2DomainFlag(sample, &domain)
	f := sample.Flags()
	f.StringVar(&scope, "scope", ros2inspection.AppScope, "Inspection graph: app or host")
	f.StringVar(&opts.MessageType, "message-type", opts.MessageType, "sensor_msgs/msg/PointCloud2 or sensor_msgs/msg/LaserScan")
	f.StringVar(&opts.TargetFrame, "target-frame", "", "Transform samples into this TF frame at capture time")
	f.IntVar(&opts.DurationSeconds, "duration", opts.DurationSeconds, "Total observation deadline in seconds, 1..60")
	f.IntVar(&opts.Count, "count", opts.Count, "Number of summaries, 1..5")
	f.IntVar(&opts.MaxPoints, "max-points", opts.MaxPoints, "Maximum decoded points per message, 100..1000000")
	f.IntVar(&opts.SamplePoints, "sample-points", opts.SamplePoints, "Number of output XYZ samples, 0..128")
	f.Float64Var(&opts.MinZ, "min-z", opts.MinZ, "Minimum output-frame Z in metres")
	f.Float64Var(&opts.MaxZ, "max-z", opts.MaxZ, "Maximum output-frame Z in metres")
	f.Float64Var(&opts.MinRange, "min-range", opts.MinRange, "Minimum output-frame range in metres")
	f.Float64Var(&opts.MaxRange, "max-range", opts.MaxRange, "Maximum output-frame range in metres")
	f.BoolVar(&opts.UseSimTime, "use-sim-time", false, "Use ROS simulation time for TF")
	group.AddCommand(sample)
	return group
}

func drainLidarSamples(stream ros2inspection.LidarStream, scope string, opts ros2inspection.LidarOptions, out io.Writer) error {
	reader, err := ros2inspection.NewLidarReader(stream, scope, opts)
	if err != nil {
		var ack *ros2inspection.LidarAcknowledgementError
		if errors.As(err, &ack) && ack.Cause != nil {
			return ros2RPCError(ack.Cause)
		}
		return ros2RPCError(err)
	}
	for i := 0; i < opts.Count; i++ {
		sample, err := reader.Next()
		if err == io.EOF {
			return fmt.Errorf("LiDAR stream ended after %d/%d summaries", i, opts.Count)
		}
		if err != nil {
			return ros2RPCError(err)
		}
		if _, err := fmt.Fprintln(out, sample.Payload); err != nil {
			return err
		}
		if sample.Fields["status"] == "unknown" {
			return fmt.Errorf("LiDAR observation is unknown; see the summary for details")
		}
	}
	return nil
}
