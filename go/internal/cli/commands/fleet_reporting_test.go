package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Model the layers transport sending application output before Started.
func streamFleetStart(ctx context.Context, cfg *appconfig.AppConfig, opts runOptions) error {
	stream := &detachedStartStream{responses: []*agentpb.RunContainerLayersResponse{
		{ResponseType: &agentpb.RunContainerLayersResponse_StdoutOutput{StdoutOutput: &agentpb.RunContainerLayersResponse_ConsoleOutput{Data: []byte("pre-start log")}}},
		detachedStarted(),
	}}
	return streamRunContainer(ctx, &grpcclient.AgentConnection{}, stream, cfg, opts)
}

// Exercise fleet scheduling and both renderers without dialing an agent.
func fleetOutput(t *testing.T, asJSON bool, run func() error) (string, []fleetRunResult, error) {
	t.Helper()
	old := jsonOutput
	jsonOutput = asJSON
	defer func() { jsonOutput = old }()
	var err error
	out, stderr := captureBoth(t, func() { err = run() })
	var rows []fleetRunResult
	if asJSON {
		if decodeErr := json.Unmarshal([]byte(out), &rows); decodeErr != nil || rows == nil {
			t.Fatalf("expected one JSON array, got %q (%v)", out, decodeErr)
		}
		started := 0
		for _, row := range rows {
			if row.OK {
				started++
			}
		}
		if got := strings.Count(stderr, "pre-start log"); got != started {
			t.Fatalf("got %d pre-start logs for %d successful deployments: %q", got, started, stderr)
		}
	}
	return out, rows, err
}

func TestFleetGroupReporting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		keep         bool
		fail, cancel string
		calls        []string
		count        int
	}{
		{"stop after second", false, "b", "", []string{"a", "b"}, 1},
		{"mixed", true, "b", "", []string{"a", "b", "c"}, 2},
		{"success", false, "", "", []string{"a", "b", "c"}, 3},
		{"canceled before start", true, "", "start", nil, 0},
		{"cancel between attempts", true, "", "a", []string{"a"}, 1},
		{"cancel in failing attempt", false, "b", "b", []string{"a", "b"}, 1},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, asJSON), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel == "start" {
					cancel()
				}
				targets := []fleetTarget{{Name: "a"}, {Name: "b"}, {Name: "c"}}
				var calls []string
				deploy := func(ctx context.Context, target fleetTarget, _ string, cfg *appconfig.AppConfig, opts runOptions) error {
					calls = append(calls, target.Name)
					fmt.Fprintln(runProgressWriter(ctx), "building")
					if target.Name == tc.cancel {
						cancel()
					}
					if target.Name == tc.fail {
						return errors.New("unreachable")
					}
					return streamFleetStart(ctx, cfg, opts)
				}
				out, rows, err := fleetOutput(t, asJSON, func() error {
					return deployFleetGroup(ctx, runOptions{detach: true, keepGoing: tc.keep}, "lab", targets, "", &appconfig.AppConfig{AppID: "org.example.demo"}, deploy)
				})
				if !slices.Equal(calls, tc.calls) {
					t.Fatalf("attempts %v want %v", calls, tc.calls)
				}
				if (err != nil) != (tc.fail != "" || tc.cancel != "") || errors.Is(err, context.Canceled) != (tc.cancel != "") {
					t.Fatalf("exit error %v", err)
				}
				if tc.fail != "" && !strings.Contains(err.Error(), fmt.Sprintf("1 of %d attempted", len(calls))) {
					t.Fatalf("incorrect failure count: %v", err)
				}
				if !asJSON {
					if !strings.Contains(out, fmt.Sprintf("Deployed to %d/3 device(s)", tc.count)) {
						t.Fatalf("wrong summary %q", out)
					}
					return
				}
				expected := len(calls)
				if tc.cancel != "" {
					expected = len(targets)
				}
				if len(rows) != expected {
					t.Fatalf("unexpected rows %+v", rows)
				}
				for i, row := range rows {
					want := fleetRunResult{Device: targets[i].Name, OK: true}
					if i >= len(calls) {
						want.OK = false
						want.Error = context.Canceled.Error()
					} else if want.Device == tc.fail {
						want.OK = false
						want.Error = "unreachable"
					}
					if row != want {
						t.Fatalf("row %d got %+v want %+v", i, row, want)
					}
				}
			})
		}
	}
}

func TestFleetManifestReporting(t *testing.T) {
	for _, tc := range []struct {
		name            string
		keep            bool
		failures        string
		cancel, missing bool
		calls           []string
	}{
		{"later success", true, "a", false, false, []string{"a", "b"}},
		{"first failure stops", false, "a", false, false, []string{"a"}},
		{"two failures", true, "ab", false, false, []string{"a", "b"}},
		{"all complete", true, "", false, false, []string{"a", "b"}},
		{"cancel", true, "", true, false, []string{"a"}},
		{"later invalid component", true, "a", false, true, []string{"a"}},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, asJSON), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dir := t.TempDir()
				manifest := &appconfig.FleetManifest{Components: map[string]*appconfig.ComponentConfig{}}
				targets := map[string][]fleetTarget{}
				for _, id := range []string{"b", "a"} {
					manifest.Components[id] = &appconfig.ComponentConfig{Path: id, Tags: []string{id}}
					targets[id] = []fleetTarget{{Name: "same-device"}}
					if id == "b" && tc.missing {
						continue
					}
					if err := os.Mkdir(filepath.Join(dir, id), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, id, "wendy.json"), []byte(`{"appId":"org.example.demo"}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				var calls []string
				deploy := func(ctx context.Context, _ fleetTarget, path string, cfg *appconfig.AppConfig, opts runOptions) error {
					id := filepath.Base(path)
					calls = append(calls, id)
					if tc.cancel {
						cancel()
					}
					if strings.Contains(tc.failures, id) {
						return errors.New("unreachable")
					}
					return streamFleetStart(ctx, cfg, opts)
				}
				out, rows, err := fleetOutput(t, asJSON, func() error {
					return deployFleetManifest(ctx, runOptions{detach: true, keepGoing: tc.keep, yes: true}, dir, manifest, false, "", 0, targets, nil, deploy)
				})
				if !slices.Equal(calls, tc.calls) {
					t.Fatalf("attempts %v want %v, error %v", calls, tc.calls, err)
				}
				if (err != nil) != (tc.failures != "" || tc.cancel) || errors.Is(err, context.Canceled) != tc.cancel {
					t.Fatalf("exit error %v", err)
				}
				for _, id := range tc.failures {
					if !strings.Contains(err.Error(), fmt.Sprintf("component %q: 1 of 1 attempted", string(id))) {
						t.Fatalf("missing component failure: %v", err)
					}
				}
				if tc.missing && !strings.Contains(err.Error(), "no wendy.json") {
					t.Fatalf("lost setup error: %v", err)
				}
				if !asJSON {
					if strings.Contains(out, "Fleet deploy complete.") != (err == nil) {
						t.Fatalf("misleading completion %q for %v", out, err)
					}
					return
				}
				if len(rows) != len(calls) {
					t.Fatalf("unexpected rows %+v", rows)
				}
				for i, row := range rows {
					want := fleetRunResult{Component: calls[i], Device: "same-device", OK: true}
					if strings.Contains(tc.failures, calls[i]) {
						want.OK = false
						want.Error = "unreachable"
					}
					if row != want {
						t.Fatalf("row %d got %+v want %+v", i, row, want)
					}
				}
			})
		}
	}
}
