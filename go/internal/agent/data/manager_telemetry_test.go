package data

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/timesync"
)

func TestEpisodeSamplerFollowsTelemetrySelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		m, err := NewManager(root)
		if err != nil {
			t.Fatal(err)
		}
		var warnings []string
		m.SetWarnLogger(func(message string) { warnings = append(warnings, message) })
		m.SetConsensusProvider(func(context.Context) (timesync.Consensus, error) {
			return timesync.Consensus{Confidence: "unbounded"}, nil
		})

		// The five-minute clock observation still belongs to this episode,
		// even though it has no telemetry file to append to.
		if _, err := m.Start(StartOptions{Sources: []string{"applications"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(5*time.Minute + time.Millisecond)
		without, err := m.Stop(AdHocEpisodeKey)
		if err != nil {
			t.Fatal(err)
		}
		if len(warnings) != 0 {
			t.Errorf("unexpected warnings without telemetry: %v", warnings)
		}
		if _, err := os.Stat(filepath.Join(root, without.ID, "telemetry.jsonl")); !os.IsNotExist(err) {
			t.Errorf("unselected telemetry file: got %v, want not found", err)
		}
		if without.RoughtimeRounds != 3 {
			t.Errorf("got %d clock observations, want opening, periodic and closing", without.RoughtimeRounds)
		}

		if _, err := m.Start(StartOptions{Sources: []string{"telemetry"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(2*time.Second + time.Millisecond)
		with, err := m.Stop(AdHocEpisodeKey)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := os.ReadFile(filepath.Join(root, with.ID, "telemetry.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(rows, []byte("\n")) != 2 || len(with.Sources) != 1 || with.Sources[0].Count != 2 {
			t.Fatalf("want two sampled and counted telemetry rows, got %q and %+v", rows, with.Sources)
		}
	})
}
