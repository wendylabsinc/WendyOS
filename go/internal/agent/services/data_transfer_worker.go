package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

const (
	// transferChunkBytes is the payload size per UploadEpisodeChunk message. The
	// cloud ingest contract caps a chunk at 1 MiB of data; we send exactly that
	// (except the final short chunk of each file).
	transferChunkBytes = 1 << 20

	// transferMaxAttempts bounds how many times a single episode is retried
	// before the worker gives up and records it as permanently "failed".
	//
	// The budget pays only for failures that belong to THIS episode: a server
	// that rejects its manifest or its stream (InvalidArgument, Internal,
	// FailedPrecondition and anything else answered for that one stream). It
	// does not pay for the network. A transport failure (Unavailable,
	// DeadlineExceeded, a dead connection) says nothing about the episode and
	// every queued episode would meet it identically, so it costs wall clock
	// through the pass-level backoff and leaves the attempt counter untouched;
	// see transportStalled. Verification failures are terminal on the first
	// occurrence and do not consume the budget either.
	transferMaxAttempts = 5

	// transferBackoffBase is the first pass-level backoff step. Successive
	// failed passes double it, with jitter, up to transferMaxBackoff.
	transferBackoffBase = time.Second

	// transferMaxBackoff caps the per-pass exponential backoff between failed
	// upload passes, matching the telemetry flusher's ceiling.
	transferMaxBackoff = 60 * time.Second

	// transferIdlePause is the pause between successful passes when there is no
	// backlog, to avoid busy-looping the disk scan.
	transferIdlePause = 10 * time.Second

	// Each occupied slot has its own mTLS connection and HTTP/2 flow-control
	// window. Bound the number of pinned episodes, open files and chunk buffers.
	hostedStreams = 4
	// A recently started worker catches up roughly the last quarter-hour
	// of minute-long recordings while making progress on older episodes.
	hostedRecentEpisodes  = 16
	hostedBacklogInterval = 12
	// Give other routes a turn and refresh credentials on a large backlog.
	maxRouteUploads = 24
	// A large episode may take much longer. Only a lack of progress times out.
	hostedProgressTimeout = 2 * time.Minute

	// transferRequeueInterval is how often the worker re-arms episodes it has
	// already marked "failed".
	//
	// EpisodesAwaitingUpload returns only "pending" and "uploading", so a
	// failed episode is invisible to every later pass and nothing would look at
	// it again. Re-arming only at process start meant an outage that outlived
	// one episode's retry budget stranded the backlog until somebody restarted
	// the agent. Half an hour is long enough that a genuinely unshippable
	// episode is not retried in a tight loop, and short enough that a device
	// nobody is watching recovers on its own.
	transferRequeueInterval = 30 * time.Minute
)

// errIngestBlocked wraps a failure that says the ROUTE is wrong rather than the
// episode. The worker skips the remaining episodes for that destination and
// preserves their retry budgets.
type errIngestBlocked struct {
	code  codes.Code
	cause error
}

func (e *errIngestBlocked) Error() string {
	return fmt.Sprintf("ingest endpoint rejected the request as %s: %v", e.code, e.cause)
}
func (e *errIngestBlocked) Unwrap() error { return e.cause }

// ingestBlocked reports whether err is a route/configuration failure rather
// than a transport one.
//
// These three codes share a property that no amount of retrying changes: the
// endpoint understood us and refused. Unimplemented is the one that matters
// most in practice, because dialling a host that does not serve
// DataIngestService (the enrolled cloud host, when no ingest endpoint is
// configured) returns exactly that, and treating it as transient quietly
// converts every sealed episode on the device into a permanent failure.
func ingestBlocked(err error) *errIngestBlocked {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	switch st.Code() {
	case codes.Unimplemented, codes.Unauthenticated, codes.PermissionDenied:
		return &errIngestBlocked{code: st.Code(), cause: err}
	}
	return nil
}

// errTransportStalled wraps a failure that says the NETWORK is down rather than
// that the episode is bad. Like errIngestBlocked it is a pass-level condition,
// but unlike it the cure is time rather than a configuration change, so the
// worker backs the whole pass off and tries again.
type errTransportStalled struct {
	code  codes.Code
	cause error
}

func (e *errTransportStalled) Error() string {
	return fmt.Sprintf("ingest transport is unavailable (%s): %v", e.code, e.cause)
}
func (e *errTransportStalled) Unwrap() error { return e.cause }

// transportStalled reports whether err is the network failing rather than this
// episode failing.
//
// This distinction is the difference between an outage and a data loss. The
// ingest client is built with grpc.NewClient, which connects lazily, so an
// offline device does not fail when it dials: it fails on the first call of
// each episode, with Unavailable. Charged to the episode, roughly a minute of
// outage spent the whole five-attempt budget of every queued episode and marked
// them all permanently failed, and only a restart brought them back. Charged to
// the pass, the same outage costs wall clock and nothing else.
//
// Unavailable covers the dial and connection failures grpc.NewClient defers to
// call time; DeadlineExceeded covers a link too slow or too broken to finish.
// context.DeadlineExceeded is included because a client-side timeout arrives
// unwrapped from some call sites. Every other code, including Unknown, stays
// with the episode: those are answers from a server that reached us.
func transportStalled(err error) *errTransportStalled {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &errTransportStalled{code: codes.DeadlineExceeded, cause: err}
	}
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded:
		return &errTransportStalled{code: st.Code(), cause: err}
	}
	return nil
}

// Upload workflow states persisted in Manifest.Upload.State. These mirror the
// vocabulary the data manager already understands (see awaitingUpload).
const (
	uploadStatePending   = "pending"
	uploadStateUploading = "uploading"
	uploadStateUploaded  = "uploaded"
	uploadStateFailed    = "failed"
)

// A hosted destination needs the device certificate to select its tenant route.
// Keep it distinct from explicit hosts, including URLs such as https://wendy/.
type ingestDestination struct {
	host       string
	wendyCloud bool
}

func parseIngestDestination(raw string) ingestDestination {
	raw = strings.TrimSpace(raw)
	if strings.EqualFold(raw, "wendy") || strings.EqualFold(raw, "default") {
		return ingestDestination{wendyCloud: true}
	}
	return ingestDestination{host: normalizeEndpoint(raw)}
}

func (d ingestDestination) String() string {
	if d.wendyCloud {
		return "wendy"
	}
	return d.host
}

type ingestClientFactory func(ctx context.Context, dest ingestDestination) (client cloudpb.DataIngestServiceClient, closeFn func(), err error)

// DataTransferWorker uploads sealed episodes to the cloud DataIngestService. It
// consumes Manifest.Upload as a durable queue: episodes marked "pending" (and,
// after a crash, "uploading") are streamed to the cloud and the manifest is
// resealed at every state transition, so the worker is at-least-once and
// crash-safe. It presents the device's own enrolled certificate, the one
// provisioning obtained and persisted, and holds no certificate of its own.
type DataTransferWorker struct {
	logger          *zap.Logger
	manager         *data.Manager
	provisioningSvc *ProvisioningService // nil in tests
	factory         ingestClientFactory  // set in tests; production builds one from provisioningSvc

	maxAttempts int
	// lastBlockedCause is the most recent route-level rejection, so a blocked
	// endpoint is reported once rather than once a minute forever.
	lastBlockedCause string
	// defaultDestination applies to campaigns that omit upload.destination.
	// Its zero value keeps episodes on the device.
	defaultDestination ingestDestination
	// identityLogged makes the "no identity" report a once-per-process event.
	// Without it a device that is enrolled with Cloud but has no certificate
	// on disk would log the same line on every pass, for ever.
	identityLogged bool
	// The hosted route has one dispatcher. Its ordering survives queue
	// refreshes and pass boundaries, but never owns an episode or a pin.
	hostedOrder hostedUploadOrder
	// At most one wave of interrupted hosted streams. An unavailable
	// manifest must not monopolize the route beyond a retry interval.
	hostedInterrupted []string
	hostedReplayUntil time.Time
	// onWiFi reports whether the device is currently on Wi-Fi, gating campaigns
	// whose upload.when is "wifi". When nil, no network-type signal is wired and
	// "wifi" is treated as "always" (see resolveShouldUpload).
	onWiFi func() bool
	// requeueInterval is how often the Run loop re-arms episodes that were
	// marked "failed" (see transferRequeueInterval).
	requeueInterval time.Duration
	// now, newSleeper, wait and newTicker are injection points for
	// deterministic tests; all four default to real time. newSleeper paces the
	// byte stream, wait drives the Run loop's backoff and idle pause, and
	// newTicker drives the periodic requeue.
	now        func() time.Time
	newSleeper func(ctx context.Context) func(time.Duration)
	wait       func(ctx context.Context, d time.Duration)
	newTicker  func(d time.Duration) (<-chan time.Time, func())
}

// NewDataTransferWorker builds a worker that reads the enrolled device
// identity from the ProvisioningService at run time, dialling the ingest
// endpoint over mutual TLS when a slot first has work.
func NewDataTransferWorker(logger *zap.Logger, manager *data.Manager, provisioningSvc *ProvisioningService) *DataTransferWorker {
	w := &DataTransferWorker{
		logger:          logger,
		manager:         manager,
		provisioningSvc: provisioningSvc,
		maxAttempts:     transferMaxAttempts,
		requeueInterval: transferRequeueInterval,
		now:             time.Now,
		newSleeper:      contextSleeper,
		wait:            waitFor,
		newTicker:       realTicker,
	}
	w.factory = w.dialFactory
	return w
}

// SetIngestEndpoint sets the device-wide DEFAULT destination episodes upload to
// when their campaign does not name one. endpoint may be a bare host, host:port,
// an http(s):// URL, or an alias (`wendy`/`default`); empty leaves uploads off
// by default, so a campaign must opt in. main calls this from
// WENDY_DATA_INGEST_URL for dev and test.
//
// Identity is the enrolled device certificate, presented in the TLS handshake
// and read by the ingest service from the validated leaf. No request header
// carries identity: the header this worker once attached on the override path
// was a self-asserted identity, and the service no longer reads it.
func (w *DataTransferWorker) SetIngestEndpoint(endpoint string) {
	w.defaultDestination = parseIngestDestination(endpoint)
}

// IngestEndpoint reports the configured endpoint, empty when uploads are
// disabled.
func (w *DataTransferWorker) IngestEndpoint() string { return w.defaultDestination.String() }

// normalizeEndpoint reduces an endpoint value to the host[:port] form the
// cloud dialler expects, tolerating URL-shaped input.
func normalizeEndpoint(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	return host
}

// contextSleeper returns a sleep function that returns early when ctx is done,
// so backoff and bandwidth pacing stay responsive to shutdown.
func contextSleeper(ctx context.Context) func(time.Duration) {
	return func(d time.Duration) {
		if d <= 0 {
			return
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
	}
}

// waitFor blocks for d, returning early when ctx is done. It is the production
// implementation of DataTransferWorker.wait.
func waitFor(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// realTicker is the production implementation of DataTransferWorker.newTicker.
func realTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// errNoIdentity is returned when the agent holds no enrolled device identity.
// It is not a transient dial failure and no retry can clear it: the device has
// to finish provisioning first.
var errNoIdentity = errors.New("data transfer worker: the agent holds no enrolled device identity")

// ingestIdentity returns the client certificate the worker presents to the
// ingest endpoint.
//
// There is exactly one identity and there is no fallback. It is the leaf,
// chain and key that provisioning persists: StartACMEProvisioning enrols the
// device against pki-core over Automatic Certificate Management Environment
// (ACME) with an External Account Binding and hands the result to
// persistProvisioning, which writes provisioning.json and device-key.pem and
// holds the same triple in memory; ProvisioningCerts is the read side. The
// legacy Cloud enrolment path fills the same three fields, so a device on
// either path presents whatever certificate it actually enrolled with and the
// worker never chooses between two identities.
//
// The caller owns keyData and must zero it.
func (w *DataTransferWorker) ingestIdentity() (certPEM, chainPEM string, keyData []byte, err error) {
	certPEM, chainPEM, keyData = w.provisioningSvc.ProvisioningCerts()
	if certPEM == "" || len(keyData) == 0 {
		clear(keyData)
		return "", "", nil, errNoIdentity
	}
	return certPEM, chainPEM, keyData, nil
}

// dialFactory is the production ingestClientFactory: it waits for provisioning,
// dials the cloud over mTLS, and returns a DataIngestService client.
func (w *DataTransferWorker) dialFactory(ctx context.Context, dest ingestDestination) (cloudpb.DataIngestServiceClient, func(), error) {
	if _, _, _, enrolled := w.provisioningSvc.ProvisioningInfo(); !enrolled {
		return nil, nil, errors.New("data transfer worker: not provisioned")
	}
	if dest == (ingestDestination{}) {
		return nil, nil, errors.New("data transfer worker: no ingest endpoint configured")
	}
	certPEM, chainPEM, keyData, err := w.ingestIdentity()
	if err != nil {
		if !w.identityLogged {
			w.identityLogged = true
			w.logger.Error("data transfer worker: no enrolled device identity; " +
				"episode uploads will not be attempted until the device is provisioned")
		}
		return nil, nil, err
	}
	defer clear(keyData)
	host := dest.host
	if dest.wendyCloud {
		host, err = hostedIngestHost(certPEM)
		if err != nil {
			return nil, nil, err
		}
	}
	conn, err := cloudrelay.DialCloud(host, certPEM, chainPEM, keyData)
	if err != nil {
		return nil, nil, err
	}
	w.identityLogged = false
	w.logger.Debug("data transfer worker: dialled ingest", zap.String("host", host))
	return cloudpb.NewDataIngestServiceClient(conn), func() { _ = conn.Close() }, nil
}

// Run drives the transfer worker until ctx is cancelled. It waits for the agent
// to be provisioned, then continuously drains the upload backlog with
// exponential backoff between failed passes (1s to 60s). It blocks; start it in
// a goroutine.
func (w *DataTransferWorker) Run(ctx context.Context) {
	if w.factory == nil || w.manager == nil {
		return
	}
	if w.provisioningSvc != nil {
		for {
			if _, _, _, enrolled := w.provisioningSvc.ProvisioningInfo(); enrolled {
				break
			}
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}

	wait := w.wait
	if wait == nil {
		wait = waitFor
	}
	newTicker := w.newTicker
	if newTicker == nil {
		newTicker = realTicker
	}
	interval := w.requeueInterval
	if interval <= 0 {
		interval = transferRequeueInterval
	}

	// Re-arm the episodes that exhausted their budget. A restart is usually
	// what follows fixing whatever broke uploads, but an outage that outlasts
	// the budget needs no fixing at all and no restart should be required to
	// recover from it, so this also runs on a slow ticker below.
	requeue := func(trigger string) {
		moved, err := w.manager.RequeueFailedUploads()
		switch {
		case err != nil:
			w.logger.Warn("data transfer worker: requeue of failed episodes failed",
				zap.String("trigger", trigger), zap.Error(err))
		case moved > 0:
			w.logger.Info("data transfer worker: requeued previously failed episodes",
				zap.Int("episodes", moved), zap.String("trigger", trigger))
		}
	}
	requeue("startup")

	tickC, stopTicker := newTicker(interval)
	defer stopTicker()

	w.logger.Info("data transfer worker: started")
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-tickC:
			requeue("periodic")
		default:
		}
		err := w.runPass(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			delay := passBackoff(attempt)
			blocked := ingestBlocked(err)
			stalled := transportStalled(err)
			switch {
			// A blocked route persists until someone changes configuration, so
			// it would otherwise log identically every minute forever. Say it
			// loudly once, then keep it at debug until the cause changes.
			case blocked != nil:
				if w.lastBlockedCause != blocked.Error() {
					w.lastBlockedCause = blocked.Error()
					w.logger.Error("data transfer worker: ingest endpoint rejected uploads",
						zap.String("code", blocked.code.String()), zap.Error(blocked))
				} else {
					w.logger.Debug("data transfer worker: ingest still blocked", zap.Error(blocked))
				}
			case stalled != nil:
				w.lastBlockedCause = ""
				w.logger.Warn("data transfer worker: ingest transport is unavailable",
					zap.String("code", stalled.code.String()), zap.Duration("backoff", delay), zap.Error(stalled))
			default:
				w.lastBlockedCause = ""
				w.logger.Warn("data transfer worker: pass failed", zap.Duration("backoff", delay), zap.Error(err))
			}
			wait(ctx, delay)
			if attempt < 6 { // 2^6 = 64s > 60s cap
				attempt++
			}
			continue
		}
		attempt = 0
		wait(ctx, transferIdlePause)
	}
}

// passBackoff returns how long to wait after the attempt-th consecutive failed
// pass: transferBackoffBase doubled per attempt, capped at transferMaxBackoff,
// then jittered over the upper half of that window.
//
// The jitter is not decoration. A fleet whose devices all lost the same uplink
// resumes on the same schedule without it, and every one of them retries in the
// same second the link returns.
func passBackoff(attempt int) time.Duration {
	d := transferBackoffBase << attempt
	if d > transferMaxBackoff || d <= 0 {
		d = transferMaxBackoff
	}
	half := d / 2
	return half + time.Duration(rand.Float64()*float64(half))
}

// runPass drains each destination independently. Route failures back off the
// next pass, leaving affected episodes queued.
func (w *DataTransferWorker) runPass(ctx context.Context) error {
	episodes, err := w.manager.EpisodesAwaitingUpload()
	if err != nil {
		return fmt.Errorf("enumerate upload backlog: %w", err)
	}
	now := w.now()

	// A backlog may mix campaigns with different upload destinations. Never
	// share a connection across routes.
	byDest := map[ingestDestination][]data.Manifest{}
	order := make([]ingestDestination, 0, 1)
	for _, mf := range episodes {
		// Honor backoff: a pending episode whose next-attempt time is in the
		// future is skipped this pass.
		if mf.Upload.State == uploadStatePending && mf.Upload.NextAttemptUnixNanos > now.UnixNano() {
			continue
		}
		dest := w.destinationFor(mf)
		if dest == (ingestDestination{}) {
			// No destination for this episode's campaign and no device-wide
			// default: it is not meant to leave the device. Skip it; it stays
			// sealed in the quota-bounded store, not uploaded anywhere.
			continue
		}
		if _, seen := byDest[dest]; !seen {
			order = append(order, dest)
		}
		byDest[dest] = append(byDest[dest], mf)
	}

	var routeErrors []error
	for _, dest := range order {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.uploadTo(ctx, dest, byDest[dest]); err != nil {
			routeErrors = append(routeErrors, fmt.Errorf("upload to %q: %w", dest, err))
		}
	}
	return errors.Join(routeErrors...)
}

func (w *DataTransferWorker) uploadTo(ctx context.Context, dest ingestDestination, episodes []data.Manifest) error {
	// The limiter is per episode. Keep a capped route serial so two uploads
	// never spend one campaign's bandwidth allowance independently.
	uncappedHosted := dest.wendyCloud && !slices.ContainsFunc(episodes, func(mf data.Manifest) bool {
		if w.uploadRate(mf) == 0 {
			return false
		}
		allowed, _ := w.resolveShouldUpload(mf)
		return allowed
	})
	if !uncappedHosted {
		return w.uploadSerial(ctx, dest, episodes, 0)
	}
	if len(w.hostedInterrupted) > 0 && w.now().Before(w.hostedReplayUntil) {
		// Restarting several large partial files together can cause the
		// same outage indefinitely. Retry just those files one at a time.
		var retry []data.Manifest
		for _, mf := range episodes {
			if slices.Contains(w.hostedInterrupted, mf.ID) {
				retry = append(retry, mf)
			}
		}
		if len(retry) > 0 {
			err := w.uploadSerial(ctx, dest, retry, hostedProgressTimeout)
			// A refused connection is common while ingest restarts. Keep
			// the IDs until it accepts work. A file that stalls by itself
			// must not keep the rest of the queue waiting indefinitely.
			if stalled := transportStalled(err); stalled == nil || stalled.code != codes.Unavailable || interruptedStream(err) {
				w.hostedInterrupted = nil
			}
			return err
		}
	}
	w.hostedInterrupted = nil
	return w.uploadHosted(ctx, dest, episodes)
}

func (w *DataTransferWorker) uploadSerial(ctx context.Context, dest ingestDestination, episodes []data.Manifest, timeout time.Duration) error {
	var client cloudpb.DataIngestServiceClient
	sent := 0
	for _, mf := range episodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.destinationFor(mf) != dest {
			continue
		}
		if ok, reason := w.resolveShouldUpload(mf); !ok {
			w.logger.Debug("data transfer worker: skipping episode", zap.String("episode", mf.ID), zap.String("reason", reason))
			continue
		}
		if client == nil {
			var closeFn func()
			var err error
			client, closeFn, err = w.factory(ctx, dest)
			if err != nil {
				return err
			}
			defer closeFn()
		}
		if err := w.processEpisode(ctx, client, mf, timeout); err != nil {
			return err
		}
		sent++
		if sent == maxRouteUploads {
			break
		}
	}
	return nil
}

// uploadHosted gives small queues a pair of newest and oldest slots. Under
// sustained backlog it fills recent gaps in capture order, with turns for
// freshness and older episodes. The dispatcher alone dials, claims episodes
// and releases slots. A claim survives every queue refresh within this pass.
func (w *DataTransferWorker) uploadHosted(ctx context.Context, dest ingestDestination, queue []data.Manifest) error {
	newTicker := w.newTicker
	if newTicker == nil {
		newTicker = realTicker
	}
	tick, stop := newTicker(transferIdlePause)
	defer stop()

	type result struct {
		slot int
		id   string
		err  error
	}
	var interrupted []string
	done := make(chan result, hostedStreams)
	var clients [hostedStreams]cloudpb.DataIngestServiceClient
	var busy [hostedStreams]bool
	active := 0
	// Bound the pass so a continuously refilled route still yields to other
	// destinations and periodically rechecks its enrollment and rate policy.
	budget := min(maxRouteUploads, max(hostedStreams, len(queue)))
	claimed := make(map[string]bool)
	var routeErr error
	eligible := func(mf data.Manifest) bool {
		if claimed[mf.ID] || mf.Upload.NextAttemptUnixNanos > w.now().UnixNano() ||
			w.destinationFor(mf) != dest || w.uploadRate(mf) > 0 {
			return false
		}
		allowed, _ := w.resolveShouldUpload(mf)
		return allowed
	}
	order := &w.hostedOrder
	if order.anchored && len(queue) <= hostedStreams*2 {
		// Once the backlog drains to a couple of waves, keep the same
		// newest/oldest pairing as a fresh small queue for this pass.
		order = &hostedUploadOrder{}
	}
	pending := order.prepare(ctx, queue, eligible)
	refreshQueue := func() {
		queue, routeErr = w.manager.EpisodesAwaitingUpload()
		pending = order.prepare(ctx, queue, eligible)
	}
	for {
		// If all slots are busy, leave a single tick buffered until a
		// completion makes another upload possible. No scans while saturated.
		canStart := routeErr == nil && ctx.Err() == nil && len(claimed) < budget
		if canStart && active < hostedStreams {
			select {
			case <-tick:
				refreshQueue()
				continue
			default:
			}
			slot := slices.Index(busy[:], false)
			if mf, ok := pending.pop(*order, slot); ok {
				// A refreshed queue contains all routes, including retries
				// and in-flight work. Recheck policy immediately before use.
				if !eligible(mf) {
					continue
				}
				if clients[slot] == nil {
					client, closeFn, err := w.factory(ctx, dest)
					if err != nil {
						routeErr = err
						continue
					}
					// At most one close per slot, after every in-flight call returns.
					defer closeFn()
					clients[slot] = client
				}
				claimed[mf.ID] = true
				order.claimed()
				active++
				busy[slot] = true
				go func() {
					done <- result{slot, mf.ID, w.processEpisode(ctx, clients[slot], mf, hostedProgressTimeout)}
				}()
				continue
			}
		}
		if active == 0 {
			if len(interrupted) > 1 && ctx.Err() == nil {
				w.hostedInterrupted = interrupted
				w.hostedReplayUntil = w.now().Add(transferRequeueInterval)
			}
			return errors.Join(routeErr, ctx.Err())
		}
		// On failure stop dispatching, but let in-flight uploads finish and
		// release their pins before closing any connection.
		var refresh <-chan time.Time
		if canStart && active < hostedStreams {
			refresh = tick
		}
		select {
		case <-refresh:
			refreshQueue()
		case r := <-done:
			active--
			busy[r.slot] = false
			if interruptedStream(r.err) {
				interrupted = append(interrupted, r.id)
			}
			if r.err != nil && routeErr == nil {
				routeErr = r.err
			}
		}
	}
}

// A campaign's explicit destination takes precedence over the device-wide default.
func (w *DataTransferWorker) destinationFor(mf data.Manifest) ingestDestination {
	if name := mf.Trigger.CampaignName; name != "" {
		if c, err := w.manager.CampaignForUpload(name); err == nil {
			if c.Go2LiveOnly {
				return ingestDestination{}
			}
			if dest := parseIngestDestination(c.Upload.Destination); dest != (ingestDestination{}) {
				return dest
			}
		}
	}
	return w.defaultDestination
}

// resolveShouldUpload applies the campaign upload.when policy. It returns
// whether the episode should upload now and a human-readable reason when it
// should not.
func (w *DataTransferWorker) resolveShouldUpload(mf data.Manifest) (bool, string) {
	when := "always"
	if name := mf.Trigger.CampaignName; name != "" {
		if c, err := w.manager.CampaignForUpload(name); err == nil {
			if c.Upload.When != "" {
				when = c.Upload.When
			}
		} else {
			// No plan and no record of one. `wendy data campaign remove` keeps a
			// removed plan's upload policy, so this is a plan deleted by hand.
			// The episode was queued for upload, so default to uploading it
			// rather than stranding data.
			w.logger.Warn("data transfer worker: campaign plan not found, defaulting to always",
				zap.String("episode", mf.ID), zap.String("campaign", name), zap.Error(err))
		}
	}
	switch when {
	case "manual":
		return false, "campaign upload.when is manual"
	case "wifi":
		if w.onWiFi == nil {
			// TODO(data-platform): wire a device network-type signal so "wifi"
			// gates on actually being on an unmetered Wi-Fi link. No such signal
			// is plumbed to the worker yet, so treat "wifi" as "always".
			w.logger.Debug("data transfer worker: no network-type signal, treating upload.when=wifi as always",
				zap.String("episode", mf.ID))
			return true, ""
		}
		if !w.onWiFi() {
			return false, "campaign upload.when is wifi and device is not on Wi-Fi"
		}
		return true, ""
	default:
		return true, ""
	}
}

// uploadRate returns the campaign's bandwidth ceiling in bytes/sec for the
// episode, or 0 (unlimited) when there is no campaign or no configured cap.
func (w *DataTransferWorker) uploadRate(mf data.Manifest) int64 {
	if name := mf.Trigger.CampaignName; name != "" {
		if c, err := w.manager.CampaignForUpload(name); err == nil {
			return c.UploadMaxRateBytes()
		}
	}
	return 0
}

// processEpisode uploads a single episode. All outcomes are persisted to the
// manifest; transient failures move the episode back to "pending" with a
// backoff (or to "failed" once the retry ceiling is hit), verification failures
// move it straight to "failed", and success marks it "uploaded".
//
// It returns a non-nil error ONLY when the failure is the route or the network
// rather than the episode, which is the caller's signal to skip this destination for the rest of the pass.
// The episode is left exactly as it was found in that case: it did nothing
// wrong, so it keeps its attempt count and its place in the queue.
func (w *DataTransferWorker) processEpisode(ctx context.Context, client cloudpb.DataIngestServiceClient, mf data.Manifest, progressTimeout time.Duration) error {
	// Pin the episode for the whole transfer. Quota eviction skips a pinned
	// episode, so retention cannot delete the payload from under an open
	// stream. The "uploading" state alone did not do this: enforceQuota reads
	// the pin count and nothing else, and an episode that lost its files
	// mid-transfer failed on every retry with an error that named the file
	// rather than the eviction.
	w.manager.BeginDownload(mf.ID)
	defer w.manager.EndDownload(mf.ID)

	// Mark uploading (durably) before any network work so a crash mid-transfer
	// is recoverable and the quota manager knows the payload is in flight.
	if _, err := w.manager.UpdateUploadState(mf.ID, func(ws *data.WorkflowState) {
		ws.State = uploadStateUploading
	}); err != nil {
		if w.episodeGone(mf.ID, err) {
			// Evicted between the backlog scan and the pin. There is no
			// manifest left to record anything on, and nothing to retry.
			w.logger.Info("data transfer worker: episode is gone, skipping", zap.String("episode", mf.ID))
			return nil
		}
		w.logger.Warn("data transfer worker: mark uploading failed", zap.String("episode", mf.ID), zap.Error(err))
		return nil
	}
	w.logger.Info("data transfer worker: uploading episode", zap.String("episode", mf.ID),
		zap.Int("files", len(mf.Files)), zap.String("campaign", mf.Trigger.CampaignName))

	verifyErr, retryErr := w.uploadEpisode(ctx, client, mf, progressTimeout)
	switch {
	case verifyErr != nil:
		// Server-side verification failed: the stored bytes do not match the
		// manifest checksum. This is local corruption; retrying re-sends the
		// same bytes and fails identically, so fail permanently.
		w.markFailed(mf.ID, fmt.Sprintf("verification failed: %v", verifyErr))
		w.logger.Error("data transfer worker: episode failed verification (marked failed, not retrying)",
			zap.String("episode", mf.ID), zap.Error(verifyErr))
	case retryErr != nil:
		if ctx.Err() != nil {
			// Shutdown mid-transfer: leave the episode "uploading" so the next
			// run resumes it. Nothing is silently dropped.
			w.logger.Info("data transfer worker: shutdown mid-upload, episode left for resume", zap.String("episode", mf.ID))
			return nil
		}
		if w.episodeGone(mf.ID, retryErr) {
			// Retention evicted the episode mid-transfer. Nothing to retry and
			// nothing to record: the manifest went with the payload.
			w.logger.Info("data transfer worker: episode was evicted mid-transfer, abandoning it",
				zap.String("episode", mf.ID), zap.Error(retryErr))
			return nil
		}
		if blocked := ingestBlocked(retryErr); blocked != nil {
			// The route is wrong, not the episode. Put it back exactly as it
			// was and let the caller stop the pass.
			w.restoreState(mf, blocked)
			return blocked
		}
		if stalled := transportStalled(retryErr); stalled != nil {
			// The network is down, not the episode. Charging this to the
			// episode's retry budget marks the whole backlog failed within a
			// minute of an outage, so it costs the pass wall clock instead.
			w.restoreState(mf, stalled)
			return stalled
		}
		w.handleRetryable(mf, retryErr)
	default:
		if _, err := w.manager.UpdateUploadState(mf.ID, func(ws *data.WorkflowState) {
			ws.State = uploadStateUploaded
			ws.LastError = ""
			ws.NextAttemptUnixNanos = 0
		}); err != nil {
			w.logger.Warn("data transfer worker: mark uploaded failed", zap.String("episode", mf.ID), zap.Error(err))
			return nil
		}
		w.logger.Info("data transfer worker: episode uploaded", zap.String("episode", mf.ID))
	}
	return nil
}

// episodeGone reports whether err is a not-exist failure BECAUSE the whole
// episode has left the store, which on this device means quota eviction removed
// it. That is not a retryable condition: there is nothing left to send and no
// manifest left to record an attempt on, so the worker drops it quietly.
//
// The store is re-read rather than trusting the error alone, because a single
// missing file inside an episode that is still there raises the same
// os.ErrNotExist and is a completely different thing: a real, episode-specific
// fault that must spend the retry budget and end as "failed". Treating it as an
// eviction would leave the episode "uploading" forever, retried on every pass
// and counted by nothing.
func (w *DataTransferWorker) episodeGone(id string, err error) bool {
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, _, inspectErr := w.manager.Inspect(id, false)
	return errors.Is(inspectErr, os.ErrNotExist)
}

// restoreState puts an episode back exactly as the pass found it, recording why
// the pass gave up. Used for pass-level failures, which the episode did not
// cause and must not be charged for.
func (w *DataTransferWorker) restoreState(mf data.Manifest, cause error) {
	if _, err := w.manager.UpdateUploadState(mf.ID, func(ws *data.WorkflowState) {
		ws.State = mf.Upload.State
		ws.LastError = cause.Error()
	}); err != nil && !w.episodeGone(mf.ID, err) {
		w.logger.Warn("data transfer worker: restore state failed", zap.String("episode", mf.ID), zap.Error(err))
	}
}

// handleRetryable records a failure that belongs to THIS episode: it bumps the
// attempt count and either re-queues the episode with a backoff or, once the
// ceiling is reached, marks it permanently failed. Transport failures never
// reach here; see transportStalled and transferMaxAttempts.
func (w *DataTransferWorker) handleRetryable(mf data.Manifest, cause error) {
	attempts := mf.Upload.Attempts + 1
	if attempts >= w.maxAttempts {
		w.markFailed(mf.ID, fmt.Sprintf("gave up after %d attempts: %v", attempts, cause))
		w.logger.Error("data transfer worker: episode failed after retry ceiling",
			zap.String("episode", mf.ID), zap.Int("attempts", attempts), zap.Error(cause))
		return
	}
	// Exponential backoff on the retry clock, capped.
	delay := time.Second << attempts
	if delay > transferMaxBackoff || delay <= 0 {
		delay = transferMaxBackoff
	}
	next := w.now().Add(delay).UnixNano()
	if _, err := w.manager.UpdateUploadState(mf.ID, func(ws *data.WorkflowState) {
		ws.State = uploadStatePending
		ws.Attempts = attempts
		ws.LastError = cause.Error()
		ws.NextAttemptUnixNanos = next
	}); err != nil {
		w.logger.Warn("data transfer worker: requeue failed", zap.String("episode", mf.ID), zap.Error(err))
		return
	}
	w.logger.Warn("data transfer worker: episode upload failed, requeued",
		zap.String("episode", mf.ID), zap.Int("attempts", attempts), zap.Duration("backoff", delay), zap.Error(cause))
}

func (w *DataTransferWorker) markFailed(id, detail string) {
	if _, err := w.manager.UpdateUploadState(id, func(ws *data.WorkflowState) {
		ws.State = uploadStateFailed
		ws.Attempts++
		ws.LastError = detail
		ws.NextAttemptUnixNanos = 0
	}); err != nil {
		w.logger.Warn("data transfer worker: mark failed failed", zap.String("episode", id), zap.Error(err))
	}
}

// uploadEpisode runs the Begin -> chunk stream -> Commit protocol for one
// episode. It returns (verifyErr, retryErr): verifyErr is a terminal
// verification/corruption failure, retryErr is a retryable transport failure.
// At most one is non-nil; both nil means success.
func (w *DataTransferWorker) uploadEpisode(ctx context.Context, client cloudpb.DataIngestServiceClient, mf data.Manifest, progressTimeout time.Duration) (verifyErr, retryErr error) {
	manifest, err := buildEpisodeManifest(mf)
	if err != nil {
		// A manifest we cannot even serialize is corrupt local state; do not
		// spin on it.
		return err, nil
	}

	// A connected peer can stop reading or acknowledging a stream. Bound
	// each quiet interval, including Begin and Commit. Preserve the existing
	// transport backoff and the episode retry budget on expiry.
	var idle *time.Timer
	if progressTimeout > 0 {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		idle = time.AfterFunc(progressTimeout, func() { cancel(context.DeadlineExceeded) })
		defer func() {
			idle.Stop()
			if retryErr != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				retryErr = fmt.Errorf("no ingest progress for %s: %w", progressTimeout, context.DeadlineExceeded)
			}
			cancel(nil)
		}()
	}
	begin, err := client.BeginEpisodeUpload(ctx, &cloudpb.BeginEpisodeUploadRequest{Manifest: manifest})
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	if begin.GetState() == cloudpb.EpisodeState_EPISODE_STATE_COMPLETE {
		// The server already has a complete, verified copy (idempotent replay).
		return nil, nil
	}
	if idle != nil {
		idle.Reset(progressTimeout)
	}

	// Per-file committed offsets from the server. C3 reports 0 (restart) or the
	// full size (already stored, skip); we resume at file granularity. Mid-file
	// resume is a server-side follow-up.
	committed := make(map[string]int64, len(begin.GetFiles()))
	for _, f := range begin.GetFiles() {
		// Offsets are unsigned on the wire and signed here, because that is
		// what the file APIs use. Any value a correct server can report fits;
		// one that does not is treated as "nothing committed" so the file
		// restarts from 0 rather than wrapping to a negative offset.
		if v := f.GetCommittedOffset(); v <= math.MaxInt64 {
			committed[f.GetPath()] = int64(v)
		}
	}

	rate := w.uploadRate(mf)
	sleep := w.newSleeper(ctx)
	limiter := &byteRateLimiter{ratePerSec: float64(rate), sleep: sleep}

	stream, err := client.UploadEpisodeChunk(ctx)
	if err != nil {
		return nil, fmt.Errorf("open upload stream: %w", err)
	}

	// Drain acks concurrently so large uploads do not deadlock on flow control,
	// recording the durable offset each one reports.
	//
	// Acks drive no resume decision: resume offsets come from
	// BeginEpisodeUpload's per-file FileUploadState, above. What the recorded
	// offsets answer is a different question, asked once, at commit: did the
	// whole object actually reach durable storage? A checksum the server
	// computed over a file it never finished storing is a fact about the
	// transfer, not about our bytes, and commitFailureTerminal needs to tell
	// those apart. Draining also matters for two reasons that predate this:
	// gRPC flow control stalls a large upload if the receive side is never
	// read, and a server-side stream error arrives here rather than being lost.
	//
	// The contract's hazard is a client that matches acks on `path` alone while
	// one stream carries chunks for several episodes, which credits one
	// episode's committed offset to another. This client cannot hit it. It
	// matches on the (episode_id, path) pair the contract requires, and it
	// opens exactly one UploadEpisodeChunk stream per episode, here inside
	// uploadEpisode, which processEpisode calls once per manifest. An ack that
	// names a different episode is ignored; an empty episode_id means a server
	// built before the field, and one-stream-per-episode makes `path` alone
	// unambiguous in exactly that case.
	//
	// TestUploadStreamCarriesOneEpisode pins the one-stream-per-episode
	// invariant. Batching several episodes onto one stream breaks the empty
	// episode_id fallback below; do not do it.
	//
	// acked is written only by this goroutine and read only after ackErrCh
	// delivers, which orders the writes before the reads.
	acked := make(map[string]int64, len(mf.Files))
	ackErrCh := make(chan error, 1)
	go func() {
		// Only advancing offsets for a declared file are progress. Duplicate
		// acknowledgements must not keep an otherwise stalled stream alive.
		type progress struct{ size, received uint64 }
		var files map[string]progress
		if idle != nil {
			files = make(map[string]progress, len(mf.Files))
			for _, file := range mf.Files {
				files[file.Path] = progress{uint64(file.Size), uint64(committed[file.Path])}
			}
		}
		for {
			ack, rerr := stream.Recv()
			if rerr == io.EOF {
				ackErrCh <- nil
				return
			}
			if rerr != nil {
				ackErrCh <- rerr
				return
			}
			if id := ack.GetEpisodeId(); id != "" && id != mf.ID {
				continue
			}
			path, durable := ack.GetPath(), ack.GetCommittedOffset()
			if idle != nil {
				file, known := files[path]
				received := ack.GetReceivedOffset()
				if !known || received > file.size || durable > file.size {
					continue
				}
				if received > file.received || durable > uint64(acked[path]) {
					idle.Reset(progressTimeout)
					file.received = max(file.received, received)
					files[path] = file
				}
			}
			if durable <= math.MaxInt64 && int64(durable) > acked[path] {
				acked[path] = int64(durable)
			}
		}
	}()

	sendErr := w.streamFiles(ctx, stream, mf, committed, limiter)
	// Always close the send direction so the ack reader observes EOF.
	closeErr := stream.CloseSend()
	ackErr := <-ackErrCh

	if err := streamFailure(sendErr, closeErr, ackErr); err != nil {
		return nil, &chunkStreamError{err}
	}

	if idle != nil {
		idle.Reset(progressTimeout)
	}
	commit, err := client.CommitEpisode(ctx, &cloudpb.CommitEpisodeRequest{EpisodeId: mf.ID})
	if err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	if commit.GetState() == cloudpb.EpisodeState_EPISODE_STATE_COMPLETE {
		return nil, nil
	}

	// Not complete: split the per-file verdicts into the ones that condemn our
	// bytes and the ones that only ask for the file again.
	durable := make(map[string]bool, len(mf.Files))
	for _, f := range mf.Files {
		durable[f.Path] = acked[f.Path] >= f.Size || committed[f.Path] >= f.Size
	}
	var terminal, retriable []string
	for _, v := range commit.GetFiles() {
		if v.GetOk() {
			continue
		}
		detail := fmt.Sprintf("%s: %s (expected %s, actual %s)",
			v.GetPath(), v.GetDetail(), v.GetExpectedSha256(), v.GetActualSha256())
		if commitFailureTerminal(v, durable[v.GetPath()]) {
			terminal = append(terminal, detail)
		} else {
			retriable = append(retriable, detail)
		}
	}
	// A genuine mismatch decides the episode even if other files merely need
	// re-sending: re-sending cannot change the bytes that already disagree.
	if len(terminal) > 0 {
		return errors.New(strings.Join(terminal, "; ")), nil
	}
	if len(retriable) > 0 {
		return nil, fmt.Errorf("commit needs these files sent again: %s", strings.Join(retriable, "; "))
	}
	// Commit returned a non-complete state with no per-file failure detail:
	// treat as retryable so we do not permanently fail on an ambiguous verdict.
	return nil, fmt.Errorf("commit returned state %s without completion", commit.GetState())
}

// Only concurrent losses in the data stream warrant serial replay. A dial,
// Begin or Commit failure provides no such signal.
type chunkStreamError struct{ error }

func (e *chunkStreamError) Unwrap() error { return e.error }

func interruptedStream(err error) bool {
	var stalled *errTransportStalled
	var stream *chunkStreamError
	return errors.As(err, &stalled) && errors.As(stalled, &stream)
}

// streamFailure picks the error that explains a failed chunk stream.
//
// When the server aborts a stream, the client's Send returns io.EOF: the
// transport is saying the stream is closed, not why. The reason is on the
// receive side, which the ack reader already holds. Returning the io.EOF first
// masked every server-side abort as an anonymous "stream chunks: EOF", so a
// PermissionDenied route looked like an ordinary write failure, was classified
// as neither blocked nor stalled, and burned the episode's retry budget.
func streamFailure(sendErr, closeErr, ackErr error) error {
	if sendErr != nil {
		if errors.Is(sendErr, io.EOF) && ackErr != nil {
			return fmt.Errorf("stream chunks: %w", ackErr)
		}
		return fmt.Errorf("stream chunks: %w", sendErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close send: %w", closeErr)
	}
	if ackErr != nil {
		return fmt.Errorf("chunk ack: %w", ackErr)
	}
	return nil
}

// commitFailureTerminal decides whether one failed FileVerification condemns
// the episode or merely asks for the file again. durable says whether the whole
// object reached the server's storage, from the acks on this stream or from the
// committed offset BeginEpisodeUpload reported.
//
// Exactly one shape is terminal: the server holds the complete object and the
// SHA-256 it computed over it differs from the manifest's. That is local
// corruption, re-sending the same bytes fails identically, and the episode is
// dead.
//
// Everything else is evidence about the transfer, not about our bytes, and the
// old code treating every ok == false as terminal threw away shippable
// episodes:
//   - an empty actual_sha256 means the server hashed nothing
//   - a detail naming a missing object means there is nothing stored to hash
//   - a file whose durable offset never reached its size was truncated in
//     flight, so any hash over it is a hash of a fragment
//
// Re-sending costs nothing extra: BeginEpisodeUpload reports a committed offset
// of 0 for anything not durably stored, so the next attempt streams exactly the
// files that still need bytes.
func commitFailureTerminal(v *cloudpb.FileVerification, durable bool) bool {
	if v.GetActualSha256() == "" {
		return false
	}
	if detailSaysMissing(v.GetDetail()) {
		return false
	}
	return durable
}

// detailSaysMissing reads the server's human-readable failure detail for the
// "missing object" case the wire contract names. Matching prose is a weak
// signal, which is why it is not the only one: the empty-hash and durability
// checks in commitFailureTerminal classify a server that words this differently
// without help from here.
func detailSaysMissing(detail string) bool {
	d := strings.ToLower(detail)
	return strings.Contains(d, "missing") || strings.Contains(d, "not found") || strings.Contains(d, "no such")
}

// streamFiles sends every file that still needs bytes, honoring the committed
// offset and the bandwidth ceiling.
func (w *DataTransferWorker) streamFiles(ctx context.Context, stream grpc.BidiStreamingClient[cloudpb.EpisodeChunk, cloudpb.EpisodeChunkAck], mf data.Manifest, committed map[string]int64, limiter *byteRateLimiter) error {
	buf := make([]byte, transferChunkBytes)
	for _, file := range mf.Files {
		start := committed[file.Path]
		// A non-empty file whose committed offset already covers it is durably
		// stored, so skip it. A zero-length file must NOT be skipped on a zero
		// offset: streamOneFile sends it as a single empty EOF chunk so the server
		// persists the (empty) object. Skipping it here would silently drop a file
		// the manifest lists, leaving the server unaware it exists.
		if file.Size > 0 && start >= file.Size {
			continue
		}
		if err := w.streamOneFile(ctx, stream, mf.ID, file, start, buf, limiter); err != nil {
			return err
		}
	}
	return nil
}

func (w *DataTransferWorker) streamOneFile(ctx context.Context, stream grpc.BidiStreamingClient[cloudpb.EpisodeChunk, cloudpb.EpisodeChunkAck], episodeID string, file data.File, start int64, buf []byte, limiter *byteRateLimiter) error {
	f, _, err := w.manager.OpenFile(episodeID, file.Path, start)
	if err != nil {
		return fmt.Errorf("open %s: %w", file.Path, err)
	}
	defer f.Close()

	offset := start
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			limiter.take(n)
			eof := offset+int64(n) >= file.Size
			if err := stream.Send(&cloudpb.EpisodeChunk{
				EpisodeId: episodeID,
				Path:      file.Path,
				Offset:    uint64(offset),
				Data:      buf[:n],
				Eof:       eof,
			}); err != nil {
				return fmt.Errorf("send %s @%d: %w", file.Path, offset, err)
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read %s @%d: %w", file.Path, offset, readErr)
		}
	}
	// Zero-length files: send a single empty eof chunk so the server persists
	// the object (Read returned EOF immediately, no chunk sent above).
	if file.Size == 0 && start == 0 {
		if err := stream.Send(&cloudpb.EpisodeChunk{EpisodeId: episodeID, Path: file.Path, Offset: 0, Data: nil, Eof: true}); err != nil {
			return fmt.Errorf("send empty %s: %w", file.Path, err)
		}
	}
	return nil
}

// buildEpisodeManifest projects the device manifest onto the cloud
// EpisodeManifest. The full device manifest JSON rides in attributes_json for
// fidelity; the typed fields are what the catalog indexes on.
//
// The manifest carries no org or asset. The cloud reads both from the client
// certificate presented on the connection, so there is nothing here for the
// device to assert and nothing for the server to cross-check.
func buildEpisodeManifest(mf data.Manifest) (*cloudpb.EpisodeManifest, error) {
	raw, err := json.Marshal(mf)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	files := make([]*cloudpb.EpisodeFileManifest, 0, len(mf.Files))
	for _, f := range mf.Files {
		role, err := episodeFileRole(f.Role)
		if err != nil {
			return nil, fmt.Errorf("file %s: %w", f.Path, err)
		}
		files = append(files, &cloudpb.EpisodeFileManifest{
			Path:      f.Path,
			SizeBytes: uint64(f.Size),
			Sha256:    f.SHA256,
			MediaType: f.MediaType,
			Format:    f.Format,
			SourceId:  f.SourceID,
			Role:      role,
		})
	}
	var lower, upper int64
	if len(mf.UTCObservations) > 0 {
		lower = mf.UTCObservations[0].OffsetLowerNanos
		upper = mf.UTCObservations[0].OffsetUpperNanos
	}
	trigger := mf.Trigger.Reason
	if mf.Trigger.Expression != "" {
		trigger = mf.Trigger.Expression
	}
	return &cloudpb.EpisodeManifest{
		EpisodeId:            mf.ID,
		Campaign:             mf.Trigger.CampaignName,
		CampaignRevision:     mf.Trigger.CampaignRevision,
		Trigger:              trigger,
		StartedBoottimeNanos: mf.StartedEpisodeNS,
		StoppedBoottimeNanos: mf.StoppedEpisodeNS,
		StartedUnixNanos:     mf.StartedUnixNanos,
		UtcOffsetLowerNanos:  lower,
		UtcOffsetUpperNanos:  upper,
		SystemClockStatus:    mf.SystemClockStatus,
		Files:                files,
		AttributesJson:       raw,
	}, nil
}

// episodeFileRole maps the device manifest's per-file role onto the wire enum.
//
// The manifest omits the role for capture payload and capture metadata, so an
// empty role means captured. This sends CAPTURED explicitly rather than
// leaving the field at its default, so a manifest that went through this
// mapper is distinguishable on the wire from one written by an agent built
// before the field existed.
//
// Any other string is a hard error rather than a value on the wire. The wire
// contract gives UNSPECIFIED exactly one meaning, "the sender predates this
// field", and states that a sender holding a role it cannot express MUST NOT
// send UNSPECIFIED: doing so books the file as capture payload, corrupts
// capture-only accounting, and tells the reader nothing was lost, so no
// reader can flag it. The enum has no "unknown" member to fall back to, and
// inventing one is not ours to do.
//
// Failing is the honest option because the role string is produced by this
// same repository. Every value comes from a data.FileRole constant that seal
// wrote, so a role this mapper does not know is a programming error on our
// own side: someone added a role to the manifest and did not extend this
// switch or the wire enum. It is deterministic, so a retry re-sends the same
// manifest and fails identically. buildEpisodeManifest's error reaches
// processEpisode as verifyErr, which marks the episode failed with the
// offending role recorded and does not spin on it. The gap then surfaces on
// the first episode that carries the new role, which is the whole point;
// silently mis-accounting every such file forever is the alternative.
func episodeFileRole(role string) (cloudpb.EpisodeFileRole, error) {
	switch role {
	case "":
		return cloudpb.EpisodeFileRole_EPISODE_FILE_ROLE_CAPTURED, nil
	case data.FileRoleDerived:
		return cloudpb.EpisodeFileRole_EPISODE_FILE_ROLE_DERIVED, nil
	default:
		return cloudpb.EpisodeFileRole_EPISODE_FILE_ROLE_UNSPECIFIED,
			fmt.Errorf("unmappable manifest file role %q: add it to the EpisodeFileRole wire enum and to episodeFileRole", role)
	}
}

// byteRateLimiter paces a byte stream to at most ratePerSec bytes per second by
// sleeping for the transmission time of each batch of bytes after sending it.
// A non-positive rate means unlimited. sleep is injected so tests can pace
// deterministically; production passes a context-aware sleeper.
type byteRateLimiter struct {
	ratePerSec float64
	sleep      func(time.Duration)
}

func (l *byteRateLimiter) take(n int) {
	if l == nil || l.ratePerSec <= 0 || n <= 0 || l.sleep == nil {
		return
	}
	d := time.Duration(float64(n) / l.ratePerSec * float64(time.Second))
	l.sleep(d)
}
