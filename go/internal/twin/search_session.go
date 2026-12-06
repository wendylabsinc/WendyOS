package twin

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// SearchSession exposes the same bounded search job used by the HTTP server
// to an explicitly owned robot transport. It does not create operator authority
// or renew the robot's short heartbeat lease.
type SearchSession struct {
	session *robotSession
	cancel  context.CancelFunc
	done    chan struct{}
}

type SearchStatus struct {
	State   string          `json:"state"`
	Phase   string          `json:"phase"`
	Message string          `json:"message"`
	Turns   int             `json:"turns"`
	Moves   int             `json:"moves"`
	Report  json.RawMessage `json:"report,omitempty"`
}

func StartSearchSession(parent context.Context, robot *twinrobot.SiteRobot, input twinrobot.SiteFusionRequest) (*SearchSession, error) {
	if robot == nil {
		return nil, errors.New("A robot transport is required.")
	}
	if err := twinrobot.ValidateSearchGeometry(input); err != nil {
		return nil, err
	}
	if len(input.Frame) == 0 || len(input.Frame) > 200 {
		return nil, errors.New("Invalid localization frame.")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	session := &robotSession{robot: robot, searchRoot: 1, searchCancel: cancel,
		searchState: "searching", searchPhase: "matching", searchMessage: "Checking robot observations"}
	runner := &SearchSession{session: session, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(runner.done)
		(&Server{}).searchWithCamera(ctx, cancel, session, session.searchRoot, input, nil)
	}()
	return runner, nil
}

func (s *SearchSession) Status() SearchStatus {
	s.session.searchMu.Lock()
	defer s.session.searchMu.Unlock()
	return SearchStatus{State: s.session.searchState, Phase: s.session.searchPhase, Message: s.session.searchMessage,
		Turns: s.session.searchTurns, Moves: s.session.searchMoves, Report: append(json.RawMessage(nil), s.session.searchReport...)}
}

// Stop permanently cancels this search. Reusing the handle cannot restore it.
func (s *SearchSession) Stop() {
	s.cancel()
	s.session.robot.Stop(s.session.searchRoot + 999999)
}

func (s *SearchSession) Done() <-chan struct{} { return s.done }
