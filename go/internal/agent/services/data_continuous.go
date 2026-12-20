package services

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

type continuousCampaigns struct {
	mu      sync.Mutex
	ctx     context.Context
	jobs    map[string]*continuousCampaign
	workers sync.WaitGroup
}

type continuousCampaign struct {
	revision string
	cancel   context.CancelFunc
	sealed   chan struct{}
}

// StartContinuousCampaigns restores armed rolling campaigns after the device's
// capture adapters have been registered. Shutdown seals each worker's own last
// segment before the agent releases its adapters.
func (s *DataService) StartContinuousCampaigns(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	c := &s.continuous
	c.mu.Lock()
	c.ctx = ctx
	c.jobs = make(map[string]*continuousCampaign)
	c.mu.Unlock()

	campaigns, err := s.manager.Campaigns()
	if err != nil {
		s.manager.Warnf("restoring continuous campaigns: %v", err)
	}
	for _, campaign := range campaigns {
		if !campaign.Go2LiveOnly && campaign.Capture.Mode == data.CaptureModeContinuous {
			s.reconcileContinuousCampaign(campaign.Name)
		}
	}
	return func() {
		c.mu.Lock()
		cancel()
		c.mu.Unlock()
		c.workers.Wait()
	}
}

// Read the stored plan inside the lock. A delayed deploy or arm notification
// cannot revive a job whose plan has since been replaced, disarmed or removed.
func (s *DataService) reconcileContinuousCampaign(name string) {
	c := &s.continuous
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx == nil || c.ctx.Err() != nil {
		return
	}
	campaign, err := s.manager.Campaign(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.manager.Warnf("reading continuous campaign %q: %v", name, err)
	}
	armed := err == nil && !campaign.Go2LiveOnly && campaign.State == data.CampaignStateArmed && campaign.Capture.Mode == data.CaptureModeContinuous
	if previous := c.jobs[name]; previous != nil {
		if armed && previous.revision == campaign.Revision {
			return
		}
		previous.cancel()
		delete(c.jobs, name)
	}
	if armed {
		ctx, cancel := context.WithCancel(c.ctx)
		job := &continuousCampaign{revision: campaign.Revision, cancel: cancel, sealed: make(chan struct{}, 1)}
		c.jobs[name] = job
		c.workers.Go(func() { s.runContinuousCampaign(ctx, campaign, job.sealed) })
	}
}

func (c *continuousCampaigns) segmentEnded(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if job := c.jobs[name]; job != nil {
		select {
		case job.sealed <- struct{}{}:
		default:
		}
	}
}

func (s *DataService) runContinuousCampaign(ctx context.Context, campaign data.Campaign, sealed <-chan struct{}) {
	var ownedID string
	defer func() {
		if ownedID != "" {
			s.stopCaptureIfCurrent(context.Background(), campaign.Name, ownedID)
		}
	}()

	const initialRetry = time.Second
	retry := initialRetry
	for ctx.Err() == nil {
		// A segment from the previous revision or a triggered episode may
		// still be stopping. Its seal wakes this worker regardless of owner.
		if _, active := s.manager.ActiveSession(campaign.Name); !active {
			episode, err := s.triggerCampaign(ctx, campaign, "continuous", "continuous")
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				s.manager.Warnf("starting continuous campaign %q: %v; retrying in %s", campaign.Name, err, retry)
				select {
				case <-ctx.Done():
					return
				case <-time.After(retry):
				}
				retry = min(2*retry, time.Minute)
				continue
			}
			ownedID = episode.GetId()
			retry = initialRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-sealed:
		}
	}
}
