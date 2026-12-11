package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

type watchRollingSources struct {
	started chan []data.Source
}

func (*watchRollingSources) Discover(context.Context) []data.Source {
	return []data.Source{{ID: "unitree:go2:front", Kind: "camera", Healthy: true}}
}

func (a *watchRollingSources) Start(_ context.Context, session data.CaptureSession, sources []data.Source) (runningDataCapture, error) {
	if session.ContinueOnSourceError {
		a.started <- sources
	}
	return nil, nil
}

func TestContinuousCampaignSkipsUnattendedGo2Camera(t *testing.T) {
	s, stop := continuousService(t, t.TempDir())
	adapter := &watchRollingSources{started: make(chan []data.Source, 1)}
	s.addAdapter(adapter)
	mustDeploy(t, s, strings.Replace(continuousCampaignYAML, "  - telemetry: true", "  - telemetry: true\n  - camera: \"*\"", 1))
	id := waitForContinuousSession(t, s, "")
	select {
	case sources := <-adapter.started:
		for _, source := range sources {
			if source.ID == "unitree:go2:front" {
				t.Fatal("camera requiring its pairing owner was passed to an unattended recorder")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not receive a rolling capture session")
	}
	stop()
	m, _, err := s.manager.Inspect(id, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, stats := range m.Sources {
		if stats.Source.ID == "unitree:go2:front" && stats.DropAccounting == data.DropAccountingSourceAbsent {
			return
		}
	}
	t.Fatal("manifest is missing the unavailable camera")
}
