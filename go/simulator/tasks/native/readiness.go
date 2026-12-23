package main

import (
	"context"
	"errors"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/twin"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// Preparing an episode can inspect sensor clearance without creating a
// localization search. A Stop is final even when it arrives before Start.
type preparedSearch struct {
	mu      sync.Mutex
	ctx     context.Context
	robot   *twinrobot.SiteRobot
	input   twinrobot.SiteFusionRequest
	session *twin.SearchSession
	stopped bool
}

func (p *preparedSearch) start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return errors.New("Search was stopped; create a new episode before starting.")
	}
	if p.session != nil {
		return nil
	}
	search, err := twin.StartSearchSession(p.ctx, p.robot, p.input)
	if err != nil {
		return err
	}
	p.session = search
	return nil
}

func (p *preparedSearch) current() (*twin.SearchSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.session, p.stopped
}

func (p *preparedSearch) revoke() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
}

func (p *preparedSearch) stop() {
	p.mu.Lock()
	p.stopped = true
	session := p.session
	p.mu.Unlock()
	if session != nil {
		session.Stop()
	}
}
