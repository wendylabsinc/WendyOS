package commands

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	agent "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fullTopologyProvider interface {
	FullNetTopology(context.Context, models.ExternalDevice, bool, func(meshid.Tenant, *pb.TopologyFrame) error) error
}

func runFullMeshTopology(cmd *cobra.Command, watch bool) error {
	parent := cmd.Context()
	pick, options := topologySelection(parent)
	ctx := parent
	var finish func() error
	if pick {
		ctx = context.WithValue(parent, monitoringPickerTimeoutKey{}, localMeshTopologyTimeout)
	} else {
		// The cloud tunnel can outlive its setup budget during a watch.
		var cancel context.CancelFunc
		ctx, finish, cancel = litetopology.BeginSetup(parent, localMeshTopologyTimeout)
		defer cancel()
	}
	target, err := resolveLocalMeshTopologyTarget(ctx, options...)
	if err != nil {
		return err
	}
	if target == nil {
		return errors.New("select a participating device with --device")
	}
	defer target.Close()
	if finish != nil {
		if err := finish(); err != nil {
			return err
		}
	}

	var decoder *meshtopology.Decoder
	var scope meshid.Tenant
	var complete bool
	once := errors.New("snapshot delivered")
	receive := func(tenant meshid.Tenant, f *pb.TopologyFrame) error {
		if decoder == nil {
			scope = tenant
			decoder = meshtopology.NewDecoder(tenant, meshid.Device{}, true)
		}
		if !scope.IsValid() || tenant != scope {
			return status.Error(codes.PermissionDenied, "topology entry tenant changed")
		}
		g, ready, err := decoder.Apply(f)
		if err != nil {
			return fmt.Errorf("invalid full mesh update: %w", err)
		}
		complete = ready
		if !ready {
			return nil
		}
		if g.Tenant != scope {
			return status.Error(codes.PermissionDenied, "topology tenant differs from the entry device")
		}
		if err := printFullTopology(cmd.OutOrStdout(), g, jsonOutput); err != nil {
			return err
		}
		if !watch {
			return once
		}
		return nil
	}
	if target.External != nil {
		provider, ok := target.Provider.(fullTopologyProvider)
		if !ok {
			return status.Error(codes.Unimplemented, "full topology unavailable on this device")
		}
		err = provider.FullNetTopology(parent, *target.External, watch, receive)
	} else {
		if target.Agent == nil || target.Agent.Conn == nil {
			return errors.New("full topology requires WendyOS or Wendy Lite")
		}
		err = readAgentGraph(parent, target.Agent, watch, receive)
		if !watch && decoder == nil && status.Code(err) == codes.ResourceExhausted {
			err = readAgentGraph(parent, target.Agent, true, receive)
		}
	}
	if errors.Is(err, once) || watch && errors.Is(parent.Err(), context.Canceled) {
		return nil
	}
	if err != nil {
		return err
	}
	if !complete {
		return status.Error(codes.DataLoss, "stream ended before a complete mesh snapshot")
	}
	return nil
}

func readAgentGraph(parent context.Context, conn *grpcclient.AgentConnection, watch bool, receive func(meshid.Tenant, *pb.TopologyFrame) error) error {
	client := agent.NewWendyMeshTopologyServiceClient(conn.Conn)
	accept := func(f *pb.TopologyFrame) error {
		identity, ok := observedLocalMeshTopologyIdentity(conn)
		device, err := meshid.DeviceFromPrincipal(identity.Principal)
		if !ok || err != nil {
			return status.Error(codes.Unauthenticated, "full mesh entry identity could not be verified")
		}
		return receive(device.Tenant(), f)
	}
	if !watch {
		ctx, cancel := context.WithTimeout(parent, litetopology.AggregateBudget)
		defer cancel()
		frame, err := client.GetFullLocalMeshTopology(ctx, &pb.GetFullLocalMeshTopologyRequest{})
		if err != nil {
			return err
		}
		return accept(frame)
	}
	// Give the first graph a bounded collection window, then leave an idle
	// watch alone until the caller cancels it.
	ctx, finish, cancel := litetopology.BeginSetup(parent, litetopology.AggregateBudget)
	defer cancel()
	stream, err := client.WatchFullLocalMeshTopology(ctx, &pb.WatchFullLocalMeshTopologyRequest{})
	if err != nil {
		return err
	}
	for {
		frame, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if frame.Snapshot == pb.TopologyFrame_SNAPSHOT_COMPLETE || frame.Snapshot == pb.TopologyFrame_SNAPSHOT_END {
			if err := finish(); err != nil {
				return err
			}
		}
		if err := accept(frame); err != nil {
			return err
		}
	}
}

type topologyNode struct {
	ID                string         `json:"id"`
	Principal         string         `json:"principal"`
	Name              string         `json:"name"`
	Platform          string         `json:"platform,omitempty"`
	AgentVersion      string         `json:"agentVersion,omitempty"`
	OS                string         `json:"os,omitempty"`
	OSVersion         string         `json:"osVersion,omitempty"`
	DeviceType        string         `json:"deviceType,omitempty"`
	CPUArchitecture   string         `json:"cpuArchitecture,omitempty"`
	Caps              []string       `json:"caps,omitempty"`
	DetailUnavailable bool           `json:"detailUnavailable,omitempty"`
	Status            string         `json:"status"`
	StaleAge          uint32         `json:"staleAgeSeconds,omitempty"`
	Links             []topologyLink `json:"links"`
}

type topologyLink struct {
	Peer      string `json:"peer"`
	Transport string `json:"transport"`
	Cost      uint16 `json:"cost"`
}

func endpointID(d meshid.Device) string {
	if d.IsOperator() {
		return d.Principal() + "#" + d.UUID().String()
	}
	return d.UUID().String()
}

func printFullTopology(w io.Writer, g meshtopology.Graph, asJSON bool) error {
	nodes := make([]topologyNode, 0, len(g.Details))
	names := make(map[string]string)
	count := make(map[string]int)
	for _, id := range slices.SortedFunc(maps.Keys(g.Details), meshid.Compare) {
		d := g.Details[id]
		report, ok := g.Reports[id]
		node := topologyNode{
			ID: endpointID(id), Principal: id.Principal(), Name: d.Name, Platform: d.Platform,
			AgentVersion: d.AgentVersion, OS: d.OS, OSVersion: d.OSVersion, DeviceType: d.DeviceType, CPUArchitecture: d.CPUArchitecture,
			Caps: d.Caps, DetailUnavailable: d.Unavailable, Status: report.Status.String(), StaleAge: report.StaleAge, Links: []topologyLink{},
		}
		if !ok {
			node.Status = "unreported"
		}
		for _, link := range report.Links {
			node.Links = append(node.Links, topologyLink{Peer: endpointID(link.Peer), Transport: link.Transport, Cost: link.Cost})
		}
		slices.SortFunc(node.Links, func(a, b topologyLink) int {
			return cmp.Or(cmp.Compare(a.Peer, b.Peer), cmp.Compare(a.Transport, b.Transport), cmp.Compare(a.Cost, b.Cost))
		})
		nodes = append(nodes, node)
		names[node.ID] = cmp.Or(topologyLabel(node.Name), node.ID)
		count[names[node.ID]]++
	}
	if asJSON {
		return json.NewEncoder(w).Encode(struct {
			TenantID string         `json:"tenantId"`
			Partial  bool           `json:"partial"`
			Nodes    []topologyNode `json:"nodes"`
		}{g.Tenant.String(), g.Partial, nodes})
	}
	label := func(id string) string {
		name := cmp.Or(names[id], id)
		if count[name] > 1 {
			return name + " (" + id + ")"
		}
		return name
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Local mesh · %d nodes", len(nodes))
	if g.Partial {
		out.WriteString(" · partial coverage")
	}
	out.WriteByte('\n')
	for _, node := range nodes {
		state := node.Status
		if node.StaleAge > 0 {
			state += fmt.Sprintf(" for %ds at collection", node.StaleAge)
		}
		fmt.Fprintf(&out, "\n%s  [%s, %s]\n", label(node.ID), topologyPlatform(node.Platform, node.Principal), state)
		for _, link := range node.Links {
			fmt.Fprintf(&out, "  → %s  %s  cost %d\n", label(link.Peer), cmp.Or(topologyCarrierNames[link.Transport], topologyLabel(link.Transport)), link.Cost)
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}
