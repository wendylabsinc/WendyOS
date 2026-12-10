package robotspatial

import (
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/appclock"
	"github.com/wendylabsinc/wendy/go/world/production/internal/derivedreader"
	"github.com/wendylabsinc/wendy/go/world/production/serviceaccess"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

type Session struct {
	mu      sync.Mutex
	cfg     Config
	clock   *appclock.Provider
	readers map[Source]*derivedreader.Session[spatialrecord.Observation]
	robots  map[string]Source
	closed  bool
}

func (c Config) normalized() (Config, error) {
	if c.RequestTimeoutMS == 0 {
		c.RequestTimeoutMS = 1000
	}
	if c.ClockMaxWidthMS == 0 {
		c.ClockMaxWidthMS = 5000
	}
	if c.MaxPairSkewMS == 0 {
		c.MaxPairSkewMS = 250
	}
	h, err := hex.DecodeString(c.BlueprintSHA256)
	if err != nil || len(h) != 32 || hex.EncodeToString(h) != c.BlueprintSHA256 || c.SimulationEpoch == 0 || c.SimulationAnchorUnixNS <= 0 || len(c.Robots) < 1 || len(c.Robots) > 64 || c.MaxPairSkewMS < 1 || c.MaxPairSkewMS > 1000 {
		return c, ErrRefused
	}
	ids := map[string]bool{}
	c.Robots = append([]CommissionedRobot(nil), c.Robots...)
	for _, r := range c.Robots {
		if r.RobotID == "" || len(r.RobotID) > 128 || strings.TrimSpace(r.RobotID) != r.RobotID || strings.ContainsAny(r.RobotID, "\x00\r\n") || ids[r.RobotID] || r.Source.Device == "" {
			return c, ErrRefused
		}
		selector := serviceaccess.Source{Device: r.Source.Device, App: r.Source.App, Service: r.Source.Service, Stream: r.Source.Stream, ComponentType: spatialrecord.ComponentType}
		if selector.Validate() != nil {
			return c, ErrRefused
		}
		if _, err := c.readerConfig(r.Source).Normalized(); err != nil {
			return c, ErrRefused
		}
		ids[r.RobotID] = true
	}
	return c, nil
}

func (c Config) readerConfig(source Source) derivedreader.Config {
	return derivedreader.Config{Version: 1, Tenant: c.Tenant, Site: c.Site, Device: c.Device, App: c.App, Service: c.Service, ExpectedGeneration: c.ExpectedGeneration, RootsDER: c.RootsDER, RunID: c.RunID, Frame: c.Frame, Source: source, DurationMS: 1, MaxTicks: 1, RequestTimeoutMS: c.RequestTimeoutMS, ClockMaxWidthMS: c.ClockMaxWidthMS}
}

// New requires a client connected to the agent-owned, commissioned private
// service socket. An arbitrary endpoint echoing identity is not authentication.
func New(config Config, api appv1.WorldAppServiceClient) (*Session, error) {
	c, err := config.normalized()
	if err != nil || api == nil {
		return nil, ErrRefused
	}
	clock, err := appclock.New(api, appclock.Config{Tenant: c.Tenant, Site: c.Site, Device: c.Device, App: c.App, Service: c.Service, ExpectedGeneration: c.ExpectedGeneration, ExecutionDomain: "simulation", SampleClockDomain: spatialrecord.ClockDomain(c.RunID), MaxRoundTrip: min(time.Duration(c.RequestTimeoutMS)*time.Millisecond, appv1.MaxClockResponseAge), MaxWidth: time.Duration(c.ClockMaxWidthMS) * time.Millisecond, DriftPPM: 100})
	if err != nil {
		return nil, errors.Join(ErrRefused, err)
	}
	s := &Session{cfg: c, clock: clock, readers: map[Source]*derivedreader.Session[spatialrecord.Observation]{}, robots: map[string]Source{}}
	for _, r := range c.Robots {
		s.robots[r.RobotID] = r.Source
	}
	for _, r := range c.Robots {
		if _, ok := s.readers[r.Source]; ok {
			continue
		}
		reader, err := derivedreader.NewContinuousForComponent(c.readerConfig(r.Source), api, spatialrecord.ComponentType, s.decoder(r.Source))
		if err != nil {
			s.Close()
			return nil, errors.Join(ErrRefused, err)
		}
		s.readers[r.Source] = reader
	}
	return s, nil
}

func (s *Session) decoder(source Source) derivedreader.Decoder[spatialrecord.Observation] {
	return func(p serviceorigin.PublishRequest) (derivedreader.Interpretation[spatialrecord.Observation], error) {
		var result derivedreader.Interpretation[spatialrecord.Observation]
		o, physicalUntil, err := spatialrecord.ValidatePublication(p)
		bound, exists := s.robots[o.RobotID]
		if err != nil || !exists || bound != source || o.RunID != s.cfg.RunID || o.SimulationEpoch != s.cfg.SimulationEpoch || o.SimulationAnchorUnixNS != s.cfg.SimulationAnchorUnixNS || o.Frame != s.cfg.Frame || o.BlueprintSHA256 != s.cfg.BlueprintSHA256 {
			return result, ErrRefused
		}
		return derivedreader.Interpretation[spatialrecord.Observation]{Payload: o, ID: p.Entity, RunID: o.RunID, Frame: o.Frame, SampleValidUntil: o.SampleTime().Add(p.TTL - max(p.Timing.ErrorBound, p.Timing.AgeHint)), PhysicalValidUntil: physicalUntil}, nil
	}
}

func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, r := range s.readers {
		r.Close()
	}
	return s.clock.Close()
}

func observed(o appclock.Observation) Clock {
	return Clock{SampleTime: o.SampleTime, SampleClockDomain: o.SampleClockDomain, PhysicalEarliest: o.Physical.Earliest, PhysicalLatest: o.Physical.Latest, ServerBootID: o.ServerBootID, DeploymentGeneration: o.DeploymentGeneration}
}

func (s *Session) readClock(ctx context.Context) (Clock, error) {
	o, err := s.clock.Observe(ctx)
	if err != nil {
		if errors.Is(err, appclock.ErrUnavailable) {
			return Clock{}, errors.Join(ErrUnavailable, err)
		}
		return Clock{}, errors.Join(ErrRefused, err)
	}
	return observed(o), nil
}

// ReadClock makes a fresh authenticated clock request without requiring a pose.
func (s *Session) ReadClock(ctx context.Context) (Clock, error) {
	if s == nil || ctx == nil {
		return Clock{}, ErrRefused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Clock{}, ErrRefused
	}
	return s.readClock(ctx)
}

// Query reads every requested source again. A successful empty read explicitly
// reports unavailable robots; a failed/partial read never returns old positions.
func (s *Session) Query(ctx context.Context, ids []string) (Snapshot, error) {
	if s == nil || ctx == nil || len(ids) == 0 || len(ids) > 64 {
		return Snapshot{Status: "refused"}, ErrRefused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Snapshot{Status: "refused"}, ErrRefused
	}
	wanted := map[string]bool{}
	sources := []Source{}
	seen := map[Source]bool{}
	for _, id := range ids {
		source, ok := s.robots[id]
		if !ok || wanted[id] {
			return Snapshot{Status: "refused"}, ErrRefused
		}
		wanted[id] = true
		if !seen[source] {
			sources = append(sources, source)
			seen[source] = true
		}
	}
	type read struct {
		source Source
		result derivedreader.Result[spatialrecord.Observation]
	}
	reads := []read{}
	for _, source := range sources {
		r, err := s.readers[source].Step(ctx)
		if err != nil || r.Status != "ready" || r.Clock == nil || !r.OriginAttestedInference {
			if errors.Is(err, derivedreader.ErrUnavailable) || errors.Is(err, appclock.ErrUnavailable) {
				return Snapshot{Status: "unavailable"}, errors.Join(ErrUnavailable, err)
			}
			return Snapshot{Status: "refused"}, errors.Join(ErrRefused, err)
		}
		reads = append(reads, read{source, r})
	}
	now, err := s.readClock(ctx)
	if err != nil {
		if errors.Is(err, ErrRefused) {
			return Snapshot{Status: "refused"}, err
		}
		return Snapshot{Status: "unavailable"}, err
	}
	for _, r := range reads {
		prior := r.result.Clock
		if prior.ServerBootID != now.ServerBootID || prior.DeploymentGeneration != now.DeploymentGeneration || prior.SampleClockDomain != now.SampleClockDomain || prior.SampleTime.After(now.SampleTime) || now.PhysicalLatest.Before(prior.PhysicalEarliest) {
			return Snapshot{Status: "refused"}, ErrRefused
		}
		if prior.PhysicalLatest.After(now.PhysicalLatest) {
			now.PhysicalLatest = prior.PhysicalLatest
		}
	}
	out := Snapshot{Status: "ready", Clock: now, Positions: []Position{}, Unavailable: []Unavailable{}}
	found := map[string]bool{}
	for _, r := range reads {
		for _, item := range r.result.Items {
			if item.Payload.Kind != "pose" || !wanted[item.Payload.RobotID] {
				continue
			}
			p, err := project(item, r.source, now)
			if errors.Is(err, ErrUnavailable) {
				continue
			}
			if err != nil || found[p.RobotID] {
				return Snapshot{Status: "refused"}, ErrRefused
			}
			found[p.RobotID] = true
			out.Positions = append(out.Positions, p)
		}
	}
	for _, id := range ids {
		if !found[id] {
			out.Unavailable = append(out.Unavailable, Unavailable{RobotID: id, Reason: "no_current_pose"})
		}
	}
	sort.Slice(out.Positions, func(i, j int) bool { return out.Positions[i].RobotID < out.Positions[j].RobotID })
	sort.Slice(out.Unavailable, func(i, j int) bool { return out.Unavailable[i].RobotID < out.Unavailable[j].RobotID })
	if ctx.Err() != nil {
		return Snapshot{Status: "unavailable"}, errors.Join(ErrUnavailable, ctx.Err())
	}
	return out, nil
}

func (s *Session) List(ctx context.Context) (Snapshot, error) {
	if s == nil {
		return Snapshot{Status: "refused"}, ErrRefused
	}
	ids := make([]string, 0, len(s.robots))
	for id := range s.robots {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return s.Query(ctx, ids)
}

func (s *Session) Get(ctx context.Context, id string) (Position, error) {
	r, err := s.Query(ctx, []string{id})
	if err != nil {
		return Position{}, err
	}
	if len(r.Positions) != 1 {
		return Position{}, ErrUnavailable
	}
	return r.Positions[0], nil
}

func (s *Session) QueryPair(ctx context.Context, requester, helper string) (Pair, error) {
	if requester == helper {
		return Pair{}, ErrRefused
	}
	r, err := s.Query(ctx, []string{requester, helper})
	if err != nil {
		return Pair{}, err
	}
	if len(r.Positions) != 2 {
		return Pair{}, ErrUnavailable
	}
	pair := Pair{Clock: r.Clock}
	for _, p := range r.Positions {
		if p.RobotID == requester {
			pair.Requester = p
		} else {
			pair.Helper = p
		}
	}
	pair.Relative, err = relation(pair.Requester, pair.Helper, time.Duration(s.cfg.MaxPairSkewMS)*time.Millisecond)
	if err != nil {
		return Pair{}, err
	}
	return pair, nil
}

func (s *Session) Nearby(ctx context.Context, id string, radiusM float64) (NearbyResult, error) {
	if s == nil || !finite(radiusM) || radiusM <= 0 || radiusM > 1e6 {
		return NearbyResult{}, ErrRefused
	}
	if _, known := s.robots[id]; !known {
		return NearbyResult{}, ErrRefused
	}
	r, err := s.List(ctx)
	if err != nil {
		return NearbyResult{}, err
	}
	out := NearbyResult{Clock: r.Clock, Neighbors: []Neighbor{}, Unavailable: r.Unavailable}
	for _, p := range r.Positions {
		if p.RobotID == id {
			out.Reference = p
		}
	}
	if out.Reference.RobotID == "" {
		return NearbyResult{}, ErrUnavailable
	}
	for _, p := range r.Positions {
		if p.RobotID == id {
			continue
		}
		relative, err := relation(out.Reference, p, time.Duration(s.cfg.MaxPairSkewMS)*time.Millisecond)
		if err != nil {
			out.Unavailable = append(out.Unavailable, Unavailable{RobotID: p.RobotID, Reason: "incomparable_sample_times"})
			continue
		}
		if relative.DistanceM <= radiusM {
			out.Neighbors = append(out.Neighbors, Neighbor{Position: p, Relative: relative})
		}
	}
	sort.Slice(out.Neighbors, func(i, j int) bool { return out.Neighbors[i].Relative.DistanceM < out.Neighbors[j].Relative.DistanceM })
	return out, nil
}
