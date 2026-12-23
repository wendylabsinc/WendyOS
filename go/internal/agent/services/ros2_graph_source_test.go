package services

import (
	"context"
	"errors"
	"testing"
)

type graphRuntime struct {
	countingRuntime
	targets []ROS2Target
	err     error
}

func (r *graphRuntime) FindROS2Containers(context.Context) ([]ROS2Target, error) {
	return r.targets, r.err
}

func TestROS2GraphSourceListsRunningAppsWithWhatTheyMayRead(t *testing.T) {
	rt := &graphRuntime{targets: []ROS2Target{
		{ContainerID: "c-nav", AppID: "nav", DomainID: 7, Running: true, TaskPID: 4242, SensorRead: true},
		{ContainerID: "c-viz", AppID: "viz", DomainID: 7, Running: true, TaskPID: 5151, HostNetwork: true},
		{ContainerID: "c-stopped", AppID: "stopped", DomainID: 7, SensorRead: true},
		{ContainerID: "c-anon", DomainID: 9, Running: true, TaskPID: 6161},
	}}
	graphs, err := ros2GraphSource(rt)(context.Background())
	if err != nil || len(graphs) != 3 {
		t.Fatalf("%d graphs, %v; want the three running apps", len(graphs), err)
	}
	nav, viz, anon := graphs[0], graphs[1], graphs[2]
	if nav.Key != "nav" || nav.InstanceKey != "c-nav" || nav.DomainID != 7 || nav.NetworkNamespacePID != 4242 || nav.HostNetwork {
		t.Fatalf("nav = %+v", nav)
	}
	// Whether an app holds sensor-read travels with it, so a publisher of
	// sensor data can leave out the apps that do not.
	if !nav.SensorRead || viz.SensorRead || anon.SensorRead {
		t.Fatalf("sensor-read: nav %v, viz %v, anon %v; want only nav", nav.SensorRead, viz.SensorRead, anon.SensorRead)
	}
	if !viz.HostNetwork || anon.Key != "c-anon" {
		t.Fatalf("viz = %+v, anon = %+v", viz, anon)
	}

	// A graph is verified against the app that owns its network right now.
	if !nav.Verify(context.Background()) {
		t.Fatal("a running app did not verify")
	}
	rt.targets[0].TaskPID = 4343 // restarted: same container, new process
	if nav.Verify(context.Background()) {
		t.Fatal("an app whose process changed still verified")
	}
	rt.err = errors.New("containerd is restarting")
	if nav.Verify(context.Background()) {
		t.Fatal("an app verified although the apps could not be listed")
	}
	if _, err := ros2GraphSource(rt)(context.Background()); err == nil {
		t.Fatal("a failed listing was reported as no apps")
	}
}

func TestROS2GraphSourceRetainsOnlyCameraReadersOnPartialScans(t *testing.T) {
	old := ROS2Target{ContainerID: "old", DomainID: 7, Running: true, TaskPID: 107, SensorRead: true}
	rt := &graphRuntime{targets: []ROS2Target{old}}
	cameras := ros2GraphSource(rt)
	sensors := newROS2GraphSource(rt, false)
	before, err := cameras(t.Context())
	if err != nil || len(before) != 1 {
		t.Fatalf("initial graphs %v, %v", before, err)
	}
	rt.targets = []ROS2Target{
		{ContainerID: "old", DomainID: 7, GraphUnresolved: true, SensorRead: true, HostNetwork: true},
		{ContainerID: "new", DomainID: 8, Running: true, TaskPID: 108},
		{ContainerID: "stopped", DomainID: 9},
	}
	found, err := cameras(t.Context())
	if err != nil || len(found) != 2 || found[1].InstanceKey != "new" || !found[1].Verify(t.Context()) {
		t.Fatalf("healthy graph lost in partial scan %v, %v", found, err)
	}
	if g := found[0]; g.InstanceKey != "old" || !g.RetainOnly || g.NetworkNamespacePID != 0 || g.HostNetwork || g.SensorRead || g.Verify != nil || before[0].Verify(t.Context()) {
		t.Fatalf("unresolved container can still grant access: %+v", g)
	}
	visible, err := sensors(t.Context())
	if err != nil || len(visible) != 1 || visible[0].InstanceKey != "new" {
		t.Fatalf("unresolved or stopped container changed sensor grants: %v, %v", visible, err)
	}

	// A spec read can fail even with a confirmed PID. Only the sensor bridge
	// uses that live PID directly to determine the network.
	old.GraphUnresolved = true
	rt.targets = []ROS2Target{old}
	found, err = cameras(t.Context())
	if err != nil || len(found) != 1 || !found[0].RetainOnly || found[0].NetworkNamespacePID != 0 || before[0].Verify(t.Context()) {
		t.Fatalf("unknown network passed camera verification: %v, %v", found, err)
	}
	visible, err = sensors(t.Context())
	if err != nil || len(visible) != 1 || !visible[0].SensorRead || !visible[0].Verify(t.Context()) {
		t.Fatalf("verified sensor graph changed on spec failure: %v, %v", visible, err)
	}
}
