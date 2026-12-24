package agentdial

import (
	"context"
	"crypto/x509"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

const CandidateDelay = 250 * time.Millisecond

type concurrentPinChecker struct {
	mu    sync.Mutex
	store certs.PinChecker
}

func (p *concurrentPinChecker) CheckAndUpdate(leaf *x509.Certificate, displayName string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store.CheckAndUpdate(leaf, displayName)
}

type mtlsCandidateResult struct {
	index int
	walk  *Walk
	conn  *grpcclient.AgentConnection
	err   error
}

// RaceMTLSCandidates staggers authenticated attempts in route preference order.
// A failed attempt starts the next address immediately. A success cancels the
// remaining attempts, then joins them so no connection or refusal is lost. A
// refusal stops new attempts but lets an already started attempt authenticate.
func (driver *Dialer) RaceMTLSCandidates(ctx context.Context, walk *Walk, candidates []string) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pins := walk.pins
	if pins != nil {
		pins = &concurrentPinChecker{store: pins}
	}
	// Snapshot the hook before starting workers; all workers finish before the
	// caller returns and a test can restore it.
	dial := driver.DialCandidate
	results := make(chan mtlsCandidateResult, len(candidates))
	completed := make([]*Walk, len(candidates))
	next, running := 0, 0
	startNext := func() {
		index := next
		next++
		running++
		candidateWalk := &Walk{
			driver: driver, Target: walk.Target, AllCerts: walk.AllCerts, pins: pins,
			ProbeOrder: slices.Clone(walk.ProbeOrder), tlsDebug: walk.tlsDebug,
		}
		go func() {
			conn, err := dial(raceCtx, candidateWalk, candidates[index], index == 0)
			results <- mtlsCandidateResult{index: index, walk: candidateWalk, conn: conn, err: err}
		}()
	}
	startNext()
	timer := time.NewTimer(CandidateDelay)
	defer timer.Stop()
	var winner *grpcclient.AgentConnection
	var refusal error
	stopping := false
	parentDone := ctx.Done()
	for running > 0 {
		var launch <-chan time.Time
		if !stopping && next < len(candidates) && running < MaxDialCandidates {
			launch = timer.C
		}
		select {
		case result := <-results:
			running--
			completed[result.index] = result.walk
			if result.err != nil && (errors.Is(result.err, ErrDeviceIdentityRefused) ||
				(!errors.Is(result.err, context.Canceled) && !errors.Is(result.err, context.DeadlineExceeded))) {
				if refusal == nil {
					refusal = result.err
				}
				stopping = true
			}
			if result.conn != nil {
				if winner == nil && result.err == nil && ctx.Err() == nil {
					winner = result.conn
				} else {
					result.conn.Close()
				}
				if result.err == nil {
					stopping = true
					cancel()
				}
			}
			if !stopping && next < len(candidates) && running < MaxDialCandidates {
				startNext()
				timer.Reset(CandidateDelay)
			}
		case <-launch:
			startNext()
			timer.Reset(CandidateDelay)
		case <-parentDone:
			stopping = true
			cancel()
			parentDone = nil
		}
	}
	walk.mergeCandidateResults(completed)
	if err := ctx.Err(); err != nil {
		if winner != nil {
			winner.Close()
		}
		// A peer's identity or key mismatch remains actionable even if the
		// parent was canceled while the remaining attempts were finishing.
		if refusal != nil {
			return nil, refusal
		}
		return nil, err
	}
	if winner != nil {
		// Another address may have been reassigned to an unrelated device.
		// Its refusal does not invalidate this authenticated connection.
		return winner, nil
	}
	return nil, refusal
}

// Keep diagnostic order stable even though addresses finish in any order.
// Only the primary address may decide whether plaintext is permitted.
func (w *Walk) mergeCandidateResults(completed []*Walk) {
	for index, candidate := range completed {
		if candidate == nil {
			continue
		}
		w.Attempts = append(w.Attempts, candidate.Attempts...)
		w.AnyCertRejection = w.AnyCertRejection || candidate.AnyCertRejection
		if candidate.LastMTLSErr != nil {
			w.LastMTLSErr = candidate.LastMTLSErr
		}
		if index == 0 {
			w.PrimaryOwnPortCertReject = candidate.PrimaryOwnPortCertReject
			w.PrimaryMTLSPortCertFails = candidate.PrimaryMTLSPortCertFails
			w.PrimaryMTLSPortNonCertFails = candidate.PrimaryMTLSPortNonCertFails
			w.PrimaryObservedOrg = candidate.PrimaryObservedOrg
			w.primaryObservedTenant = candidate.primaryObservedTenant
			w.PrimaryLastErr = candidate.PrimaryLastErr
			w.primaryCertificateErr = candidate.primaryCertificateErr
		}
	}
}
