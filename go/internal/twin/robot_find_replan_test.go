package twin

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestObjectSearchRechecksBlockedFirstViewOnNewScan(t *testing.T) {
	for _, mode := range []string{"clear step", "clear turn", "stale scan", "superseded"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vision := &objectSearchTestVision{seenAt: 2}
				server, _, job, owner := activeObjectFixture(t, vision)
				owner.mu.Lock()
				owner.stepFault = fmt.Errorf("%w: missing floor ahead", twinrobot.ErrDiscoveryBlocked)
				owner.lookFault = fmt.Errorf("%w: missing floor for turn", twinrobot.ErrDiscoveryBlocked)
				owner.staleScan = true
				owner.mu.Unlock()
				token := awaitObjectToken(t, job)
				time.Sleep(time.Nanosecond)
				if w := submitObjectTestView(server, job, token, time.Now().UnixNano()); w.Code != http.StatusOK {
					t.Fatal(w.Body.String())
				}
				synctest.Wait()
				owner.mu.Lock()
				owner.stepFault, owner.lookFault = nil, nil
				switch mode {
				case "clear step":
					owner.staleScan = false
				case "clear turn":
					owner.stepFault = twinrobot.ErrDiscoveryBlocked
					owner.staleScan = false
				case "superseded":
					owner.fault = twinrobot.ErrLocalizationSearchSuperseded
				}
				owner.mu.Unlock()
				start := time.Now()
				result := awaitObjectResult(t, server, job, true)
				elapsed := time.Since(start)
				owner.mu.Lock()
				defer owner.mu.Unlock()
				if owner.backtrackChecks != 0 {
					t.Fatal("attempted a retreat before rechecking the first view")
				}
				switch mode {
				case "clear step", "clear turn":
					if result.State != "completed" || result.ObjectSearch.Views != 2 || !result.ObjectSearch.Seen ||
						(mode == "clear step" && (owner.moves != 1 || owner.turns != 0)) ||
						(mode == "clear turn" && (owner.moves != 0 || owner.turns != 1)) {
						t.Fatalf("unexpected motion after fresh scan: %s, moves %d, turns %d", result.Message, owner.moves, owner.turns)
					}
				case "stale scan":
					if result.State != "failed" || elapsed < objectSearchReplanWindow || elapsed > objectSearchReplanWindow+time.Second ||
						owner.moves+owner.turns != 0 || result.ObjectSearch.Views != 1 ||
						!strings.Contains(result.Message, "missing floor ahead") || !strings.Contains(result.Message, "missing floor for turn") {
						t.Fatalf("stale scan lost the cause or allowed motion: %s (%s)", result.Message, elapsed)
					}
				case "superseded":
					if result.State != "superseded" || owner.moves+owner.turns != 0 || result.ObjectSearch.Views != 1 {
						t.Fatalf("superseded search resumed: %s", result.Message)
					}
				}
			})
		})
	}
}

func TestObjectSearchReplansWhileBacktrackWaitsForStopEvidence(t *testing.T) {
	for _, outcome := range []string{"heading clears", "retreat settles", "never settles", "no trail then heading clears", "no trail and floor stays blocked"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{seenAt: 2})
				owner.mu.Lock()
				owner.stepFault, owner.lookFault = twinrobot.ErrDiscoveryBlocked, twinrobot.ErrDiscoveryBlocked
				owner.allowBacktrack = true
				owner.backtrackFault = fmt.Errorf("%w: waiting for post-Stop odometry", twinrobot.ErrObservationUnavailable)
				if strings.HasPrefix(outcome, "no trail") {
					owner.backtrackFault = twinrobot.ErrNoBacktrackTrail
				}
				owner.mu.Unlock()
				token := awaitObjectToken(t, job)
				time.Sleep(time.Nanosecond)
				start := time.Now()
				if w := submitObjectTestView(server, job, token, start.UnixNano()); w.Code != http.StatusOK {
					t.Fatal(w.Body.String())
				}
				waitSetupCondition(t, func() bool {
					owner.mu.Lock()
					defer owner.mu.Unlock()
					return owner.backtrackChecks > 0
				})
				owner.mu.Lock()
				switch outcome {
				case "heading clears", "no trail then heading clears":
					owner.lookFault = nil
				case "retreat settles":
					owner.backtrackFault = nil
				}
				owner.mu.Unlock()

				result := awaitObjectResult(t, server, job, true)
				owner.mu.Lock()
				defer owner.mu.Unlock()
				if owner.moves != 0 {
					t.Fatal("started a blocked translation")
				}
				switch outcome {
				case "heading clears", "no trail then heading clears":
					if result.State != "completed" || owner.turns != 1 || owner.retreats != 0 || result.ObjectSearch.Views != 2 {
						t.Fatalf("missed the newly clear turn: %s", result.Message)
					}
				case "retreat settles":
					if result.State != "completed" || owner.turns != 0 || owner.retreats != 1 || result.ObjectSearch.Views != 2 {
						t.Fatalf("failed to start one measured retreat: %s", result.Message)
					}
				case "never settles", "no trail and floor stays blocked":
					reason := "post-Stop odometry"
					if outcome == "no trail and floor stays blocked" {
						reason = twinrobot.ErrNoBacktrackTrail.Error()
					}
					if result.State != "failed" || owner.turns+owner.retreats != 0 || result.ObjectSearch.Views != 1 ||
						owner.backtrackChecks < 2 || time.Since(start) < objectSearchReplanWindow ||
						time.Since(start) > objectSearchReplanWindow+time.Second || !strings.Contains(result.Message, reason) {
						t.Fatalf("settling wait lost its deadline or cause: %s", result.Message)
					}
				}
			})
		})
	}
}
