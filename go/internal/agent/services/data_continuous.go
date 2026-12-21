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
	mu        sync.Mutex
	preparing sync.Mutex
	ctx       context.Context
	jobs      map[string]*continuousCampaign
	workers   sync.WaitGroup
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

// rotateIfCurrent runs on the segment's existing timer goroutine. Its worker
// can start the next segment while this one seals, but there is only one
// rolling remux/checksum pass across the device. If storage falls behind,
// keep the next campaign lock until the prior pass finishes.
func (s *DataService) rotateIfCurrent(name, revision, id string) {
	lock := s.keyLock(name)
	lock.Lock()
	if session, ok := s.manager.ActiveSession(name); !ok || session.ID != id {
		lock.Unlock()
		return
	}
	c := &s.continuous
	c.mu.Lock()
	job := c.jobs[name]
	if job == nil || job.revision != revision || c.ctx.Err() != nil {
		// The retiring worker owns the synchronous stop.
		c.mu.Unlock()
		lock.Unlock()
		return
	}
	// Shutdown cancels under this same mutex before waiting. A timer that
	// runs late cannot register work after shutdown has begun.
	c.workers.Add(1)
	c.mu.Unlock()
	defer c.workers.Done()

	release := sync.OnceFunc(func() {
		lock.Unlock()
		c.segmentEnded(name)
	})
	// Interrupted captures and failures before the boundary stay synchronous.
	defer release()
	_, err := s.finishCapture(context.Background(), name, release)
	if err != nil {
		s.manager.Warnf("finishing continuous episode %s: %v", id, err)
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
	var prepare <-chan time.Time
	var prepareStore <-chan time.Time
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
			prepare = nil
			prepareStore = nil
			if after := campaign.AfterTriggerDuration(); after > 8*time.Second {
				prepareStore = time.After(after - 8*time.Second)
			}
			if after := campaign.AfterTriggerDuration(); after > ros2DiscoveryTTL {
				for _, source := range campaign.Sources {
					if source.ROS2 != "" {
						prepare = time.After(after - 3*time.Second)
						break
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-sealed:
		case <-prepareStore:
			prepareStore = nil
			if session, ok := s.manager.ActiveSession(campaign.Name); ok && session.ID == ownedID {
				budget, cancel := context.WithTimeout(ctx, 4*time.Second)
				s.manager.PrepareRollingStore(budget)
				cancel()
			}
		case <-prepare:
			prepare = nil
			if session, ok := s.manager.ActiveSession(campaign.Name); ok && session.ID == ownedID {
				s.prepareRollingROS(ctx)
			}
		}
	}
}

// Use the waiting worker, never the stop timer, to refresh an expired ROS
// listing. Leave a second before rotation. Concurrent campaigns already
// share the cache so only one needs to run the read-only topic list.
func (s *DataService) prepareRollingROS(ctx context.Context) {
	if !s.continuous.preparing.TryLock() {
		return
	}
	defer s.continuous.preparing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, adapter := range s.adapterSnapshot() {
		if ros, ok := adapter.(*ros2DataAdapter); ok {
			ros.refreshExpiredListings(ctx)
		}
	}
}
