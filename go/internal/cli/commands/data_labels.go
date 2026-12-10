package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func newDataLabelsCmd() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use: "labels <campaign>", Short: "Show the latest object labels from a camera labeling campaign",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDataClient(cmd.Context(), func(client agentpbv2.DataServiceClient) error {
				return showCameraLabels(cmd.Context(), client, args[0], cmd.OutOrStdout(), follow, jsonOutput)
			})
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Poll once per second and print changed snapshots")
	return cmd
}

type labelSnapshot struct {
	Campaign string                       `json:"campaign"`
	Revision string                       `json:"revision"`
	State    string                       `json:"state"`
	Error    string                       `json:"error,omitempty"`
	Sources  map[string]string            `json:"sources,omitempty"`
	Cameras  map[string]data.CameraLabels `json:"cameras"`
}

func showCameraLabels(ctx context.Context, client agentpbv2.DataServiceClient, name string, out io.Writer, follow, asJSON bool) error {
	var previous []byte
	for {
		reply, err := client.CampaignInspect(ctx, &agentpbv2.DataCampaignInspectRequest{Name: name})
		if err != nil {
			return err
		}
		var plan data.Campaign
		if err := json.Unmarshal(reply.GetPlanJson(), &plan); err != nil {
			return err
		}
		if plan.Inference == nil || plan.Inference.Task != data.GroundedSegmentation {
			return fmt.Errorf("campaign %q requires inference.task: grounded-segmentation to show live labels", name)
		}
		snapshot := labelSnapshot{Campaign: name, Revision: reply.GetRevision(), State: reply.GetState(), Cameras: map[string]data.CameraLabels{}}
		if status := plan.InferenceStatus; status != nil {
			snapshot.State, snapshot.Error, snapshot.Sources = status.State, status.Error, status.Sources
			if status.LatestLabels != nil {
				snapshot.Cameras = status.LatestLabels
			}
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		if !bytes.Equal(previous, raw) {
			if asJSON {
				_, err = fmt.Fprintln(out, string(raw))
			} else {
				err = snapshot.print(out)
			}
			if err != nil {
				return err
			}
			previous = raw
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s labelSnapshot) print(out io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\t%s", s.Campaign, s.State)
	if s.Error != "" {
		fmt.Fprintf(&b, "\t%s", s.Error)
	}
	b.WriteByte('\n')
	for _, source := range slices.Sorted(maps.Keys(s.Sources)) {
		frame, ok := s.Cameras[source]
		if !ok {
			fmt.Fprintf(&b, "%s\t%s\n", source, s.Sources[source])
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%s", source, s.Sources[source], frame.ReceivedAt.Format(time.RFC3339Nano))
		if len(frame.Detections) == 0 {
			b.WriteString("\tno matching objects")
		}
		for _, detection := range frame.Detections {
			fmt.Fprintf(&b, "\t%s %.0f%%", detection.Label, 100*detection.Score)
		}
		b.WriteByte('\n')
	}
	_, err := io.WriteString(out, b.String())
	return err
}
