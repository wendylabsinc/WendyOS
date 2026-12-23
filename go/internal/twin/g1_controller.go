package twin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// G1Config describes an installed mapper and room localizer. The browser never
// chooses network endpoints or supplies the mapper's credentials.
type G1Config struct{ PoseURL, MapperURL, DoorwayURL, DoorwayCA, DoorwayToken, PoseToken string }
type g1Pose struct {
	Schema    string `json:"schema"`
	Connected bool   `json:"connected"`
	SiteID    string `json:"site_id"`
	Revision  string `json:"model_revision"`
	SHA       string `json:"model_sha256"`
	Placement string `json:"placement"`
	Held      bool   `json:"pose_held"`
	Pose      *struct {
		X, Y float64
		Yaw  float64 `json:"yaw_rad"`
	} `json:"pose"`
	WalkAlignment bool   `json:"walk_alignment"`
	Epoch         string `json:"odom_epoch"`
	Confidence    struct {
		Best     float64 `json:"best"`
		RunnerUp float64 `json:"runner_up"`
	} `json:"confidence"`
	Camera struct {
		Status string `json:"status"`
		Epoch  string `json:"odom_epoch"`
	} `json:"camera_tiebreak"`
}
type g1MapperState struct {
	X, Y, Yaw  float64
	Epoch      string          `json:"odom_epoch"`
	Mode       string          `json:"mode"`
	Calibrated bool            `json:"calibrated"`
	Lost       bool            `json:"odometry_lost"`
	Map        json.RawMessage `json:"map"`
	NotReady   string          `json:"robot_not_ready"`
	HaltReason string          `json:"halt_reason"`
}
type g1Door struct {
	Name  string `json:"name"`
	A, B  [2]float64
	State string `json:"state"`
}
type g1Leg struct {
	Goal [2]float64
	Line [2]float64
	Door string
}
type g1Run struct {
	status  robotTaskStatus
	request string
	lease   time.Time
	cancel  context.CancelFunc
	done    chan struct{}
}
type G1Controller struct {
	config         G1Config
	http, doorHTTP *http.Client
	mu             sync.Mutex
	active         *g1Run
	recovering     bool
	runs           map[string]*g1Run
}

func NewG1Controller(config G1Config) (*G1Controller, error) {
	if config.PoseURL == "" && config.MapperURL == "" {
		return nil, nil
	}
	for _, raw := range []string{config.PoseURL, config.MapperURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, errors.New("G1 pose and mapper URLs must be HTTP endpoints without credentials or queries")
		}
	}
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("G1 redirects are forbidden") }}
	out := &G1Controller{config: config, http: client, runs: map[string]*g1Run{}}
	if config.DoorwayURL != "" {
		u, err := url.Parse(config.DoorwayURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || config.DoorwayToken == "" {
			return nil, errors.New("G1 doorway requires an HTTPS URL, token and pinned CA")
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(config.DoorwayCA)) {
			return nil, errors.New("Invalid G1 doorway CA")
		}
		out.doorHTTP = &http.Client{Timeout: 2 * time.Second, CheckRedirect: client.CheckRedirect, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	}
	return out, nil
}
func (c *G1Controller) call(ctx context.Context, service, path string, body, out any) error {
	base, token, client := c.config.MapperURL, "", c.http
	if service == "pose" {
		base, token = c.config.PoseURL, c.config.PoseToken
		if strings.HasSuffix(path, "auto-calibrate") {
			copy := *client
			copy.Timeout = 25 * time.Second
			client = &copy
		}
	}
	if service == "door" {
		base, token, client = c.config.DoorwayURL, c.config.DoorwayToken, c.doorHTTP
		if client == nil {
			return errors.New("G1 doorway controller is not configured")
		}
	}
	u, _ := url.Parse(base)
	if path != "" {
		u.Path = path
	}
	var data []byte
	var err error
	method := "GET"
	if body != nil {
		method = "POST"
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(payload) > 1<<20 {
		return errors.New("G1 response is too large")
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("G1 %s returned HTTP %d: %.300s", service, resp.StatusCode, payload)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(payload, out)
}
func (c *G1Controller) states(ctx context.Context) (g1Pose, g1MapperState, error) {
	var p g1Pose
	var m g1MapperState
	if err := c.call(ctx, "pose", "", nil, &p); err != nil {
		return p, m, err
	}
	if err := c.call(ctx, "mapper", "/state", nil, &m); err != nil {
		return p, m, err
	}
	if p.Schema != "wendy.g1-site-pose.v1" {
		return p, m, errors.New("Unexpected G1 pose schema")
	}
	return p, m, nil
}
func g1Readiness(p g1Pose, m g1MapperState, id, revision, sha string, idle bool) error {
	if p.SiteID != id || p.Revision != revision || p.SHA != sha {
		return errors.New("G1 room revision differs from this map")
	}
	if !p.Connected || p.Held || p.Placement != "placed" || p.Pose == nil || !p.WalkAlignment || p.Epoch == "" || p.Epoch != m.Epoch {
		return errors.New("G1 needs a live, verified pose in the current odometry epoch")
	}
	for _, v := range []float64{p.Pose.X, p.Pose.Y, p.Pose.Yaw, m.X, m.Y, m.Yaw, p.Confidence.Best, p.Confidence.RunnerUp} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("Invalid G1 pose")
		}
	}
	best, runner := p.Confidence.Best, p.Confidence.RunnerUp
	minimum := .35
	if p.Camera.Status == "confirmed" && p.Camera.Epoch == p.Epoch {
		minimum = .25
	}
	if (best < minimum && !(best >= .22 && best >= 2*math.Max(0, runner))) || best-runner < .08 {
		return errors.New("G1 wall alignment is weak or ambiguous")
	}
	if m.Lost || !m.Calibrated || m.NotReady != "" || (len(m.Map) > 0 && string(m.Map) != "null" && string(m.Map) != "false" && string(m.Map) != `""`) {
		return errors.New("G1 mapper is not ready in live odometry")
	}
	if idle && m.Mode != "idle" {
		return errors.New("G1 mapper is busy")
	}
	return nil
}
func g1Odom(p g1Pose, m g1MapperState, goal [2]float64) [2]float64 {
	angle := m.Yaw - p.Pose.Yaw
	dx, dy := goal[0]-p.Pose.X, goal[1]-p.Pose.Y
	c, s := math.Cos(angle), math.Sin(angle)
	return [2]float64{m.X + c*dx - s*dy, m.Y + s*dx + c*dy}
}
func g1DoorLegs(from, to [2]float64, doors []g1Door) ([]g1Leg, error) {
	// Choose the first crossing along the requested route, including near-jamb
	// intersections. Re-evaluate the remaining path after each doorway.
	var legs []g1Leg
	for n := 0; n <= len(doors); n++ {
		best := math.Inf(1)
		var selected *g1Door
		var line, far [2]float64
		for i := range doors {
			d := &doors[i]
			dx, dy := d.B[0]-d.A[0], d.B[1]-d.A[1]
			width := math.Hypot(dx, dy)
			if width < .1 {
				continue
			}
			cx, cy := (d.A[0]+d.B[0])/2, (d.A[1]+d.B[1])/2
			nx, ny := -dy/width, dx/width
			a, b := (from[0]-cx)*nx+(from[1]-cy)*ny, (to[0]-cx)*nx+(to[1]-cy)*ny
			if math.Abs(a) < .1 || math.Abs(b) < .1 || a*b >= 0 {
				continue
			}
			t := a / (a - b)
			ix, iy := from[0]+t*(to[0]-from[0]), from[1]+t*(to[1]-from[1])
			detour := math.Hypot(from[0]-cx, from[1]-cy) + math.Hypot(to[0]-cx, to[1]-cy) - math.Hypot(to[0]-from[0], to[1]-from[1])
			if math.Hypot(ix-cx, iy-cy) > width/2+.25 && detour > 1.2 {
				continue
			}
			if t < best {
				best = t
				selected = d
				sign := math.Copysign(1, a)
				line = [2]float64{cx + sign*nx*.7, cy + sign*ny*.7}
				far = [2]float64{cx - sign*nx*.8, cy - sign*ny*.8}
			}
		}
		if selected == nil {
			return append(legs, g1Leg{Goal: to}), nil
		}
		if selected.State != "open" {
			return nil, fmt.Errorf("Door %q is not verified open", selected.Name)
		}
		legs = append(legs, g1Leg{Goal: line}, g1Leg{Goal: far, Line: line, Door: selected.Name})
		from = far
	}
	return nil, errors.New("Doorway route did not converge")
}

func (c *G1Controller) snapshot(run *g1Run) robotTaskStatus {
	out := run.status
	out.Tasks = append([]robotTask(nil), out.Tasks...)
	out.Events = append([]robotTaskEvent(nil), out.Events...)
	out.LeaseMS = max(0, time.Until(run.lease).Milliseconds())
	return out
}
func (c *G1Controller) operation(id, op string) (robotTaskStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run := c.runs[id]
	if op == "stop" && id == "" {
		run = c.active
		if run == nil {
			return robotTaskStatus{State: "idle"}, nil
		}
	}
	if run == nil {
		return robotTaskStatus{}, actionFailure("not_found", "Unknown G1 task run")
	}
	switch op {
	case "status":
	case "renew":
		if run.status.State == "running" {
			if time.Now().Before(run.lease) {
				run.lease = time.Now().Add(taskLease)
			} else {
				run.cancel()
			}
		}
	case "stop":
		run.cancel()
	default:
		return robotTaskStatus{}, errors.New("Unknown G1 task operation")
	}
	return c.snapshot(run), nil
}
func (c *G1Controller) start(parent context.Context, id, frame, sha, kind, drink, arm string, goal [2]float64, task robotTask) (robotTaskStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recovering {
		return robotTaskStatus{}, errors.New("G1 position recovery is in progress")
	}
	encoded, _ := json.Marshal([]any{frame, sha, kind, drink, arm, goal, task})
	key := string(encoded)
	if run := c.runs[id]; run != nil {
		if run.request != key {
			return robotTaskStatus{}, actionFailure("request_id_conflict", "G1 request ID was reused with different tasks")
		}
		return c.snapshot(run), nil
	}
	if c.active != nil {
		select {
		case <-c.active.done:
		default:
			return robotTaskStatus{}, ErrRobotBusy
		}
	}
	if len(c.runs) >= 64 {
		return robotTaskStatus{}, errors.New("G1 task history is full; restart the digital twin after tasks stop")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	deadline, _ := ctx.Deadline()
	run := &g1Run{request: key, lease: time.Now().Add(taskLease), cancel: cancel, done: make(chan struct{}), status: robotTaskStatus{ID: id, State: "running", Frame: frame, Tasks: []robotTask{task}, Deadline: deadline.UnixMilli()}}
	c.active = run
	c.runs[id] = run
	go c.execute(ctx, run, sha, kind, drink, arm, goal)
	return c.snapshot(run), nil
}
func (c *G1Controller) event(run *g1Run, state, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run.status.State = state
	run.status.Events = append(run.status.Events, robotTaskEvent{At: time.Now().UnixMilli(), State: state, Message: message})
}
func (c *G1Controller) posePath(standalone, service string) string {
	u, _ := url.Parse(c.config.PoseURL)
	if strings.HasPrefix(u.Path, "/v1/") {
		return service
	}
	return standalone
}
func (c *G1Controller) execute(ctx context.Context, run *g1Run, sha, kind, drink, arm string, goal [2]float64) {
	defer close(run.done)
	defer run.cancel()
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-watchDone:
				return
			case <-tick.C:
				c.mu.Lock()
				expired := !time.Now().Before(run.lease)
				c.mu.Unlock()
				if expired {
					run.cancel()
					return
				}
			}
		}
	}()
	doorID := ""
	started := false
	// Stop acknowledgement finishes before another run can acquire the mapper.
	defer func() {
		if started {
			stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var err error
			if doorID != "" {
				err = c.call(stopCtx, "door", "/bi/stop", map[string]any{"id": doorID}, nil)
			}
			err = errors.Join(err, c.call(stopCtx, "mapper", "/stop", map[string]any{}, nil))
			if err != nil {
				c.event(run, "failed", "Stop could not be confirmed: "+err.Error())
			}
		}
	}()
	fail := func(err error) {
		state := "failed"
		if ctx.Err() != nil {
			state = "canceled"
		}
		c.event(run, state, err.Error())
	}
	frame := strings.SplitN(run.status.Frame, "/", 2)
	if len(frame) != 2 {
		fail(errors.New("Invalid room frame"))
		return
	}
	p, m, err := c.states(ctx)
	if err == nil {
		err = g1Readiness(p, m, frame[0], frame[1], sha, true)
	}
	if err != nil {
		fail(err)
		return
	}
	epoch := p.Epoch
	// Door state is required even if no doorway controller is configured. A
	// missing service must never turn a known narrow crossing into ordinary Go.
	var visibility struct {
		Doors []g1Door `json:"doors"`
	}
	err = c.call(ctx, "pose", c.posePath("/doors", "/v1/site-visibility"), map[string]any{"site_id": frame[0], "model_revision": frame[1], "summary": true}, &visibility)
	if err != nil || visibility.Doors == nil {
		fail(errors.New("G1 door geometry is unavailable"))
		return
	}
	legs, err := g1DoorLegs([2]float64{p.Pose.X, p.Pose.Y}, goal, visibility.Doors)
	if err != nil {
		fail(err)
		return
	}
	for _, leg := range legs {
		if leg.Door != "" && c.doorHTTP == nil {
			fail(errors.New("The route crosses a doorway but no doorway controller is configured"))
			return
		}
	}
	lastBeat := time.Time{}
	for index, leg := range legs {
		if ctx.Err() != nil {
			fail(ctx.Err())
			return
		}
		p, m, err = c.states(ctx)
		if err == nil {
			err = g1Readiness(p, m, frame[0], frame[1], sha, true)
		}
		if err != nil || p.Epoch != epoch {
			if err == nil {
				err = errors.New("G1 odometry changed")
			}
			fail(err)
			return
		}
		target := g1Odom(p, m, leg.Goal)
		service, path := "mapper", "/go"
		body := map[string]any{"area_clear": true, "x": target[0], "y": target[1]}
		stage := "Walking to destination"
		if leg.Door != "" {
			if math.Hypot(p.Pose.X-leg.Line[0], p.Pose.Y-leg.Line[1]) > .3 {
				fail(errors.New("G1 did not reach the doorway line-up point"))
				return
			}
			if wait := time.Until(lastBeat.Add(3200 * time.Millisecond)); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					fail(ctx.Err())
					return
				case <-timer.C:
				}
			}
			// Recheck the epoch and alignment after the ordinary-operator lease drains.
			p, m, err = c.states(ctx)
			if err == nil {
				err = g1Readiness(p, m, frame[0], frame[1], sha, true)
			}
			if err != nil || p.Epoch != epoch {
				if err == nil {
					err = errors.New("G1 alignment changed at the doorway")
				}
				fail(err)
				return
			}
			target = g1Odom(p, m, leg.Goal)
			doorID = uuid.NewString()
			service, path = "door", "/bi/start"
			body = map[string]any{"id": doorID, "doorway": true, "area_clear": true, "odom_epoch": epoch, "line_start": g1Odom(p, m, leg.Line), "goal": target}
			stage = "Crossing " + leg.Door
		} else if kind == "fetch" && index == len(legs)-1 {
			path = "/fetch"
			body["drink"], body["arm"], body["id"] = drink, arm, run.status.ID
			stage = "Approaching and fetching " + drink
		}
		c.event(run, "running", stage)
		started = true
		var accepted struct {
			Accepted bool   `json:"accepted"`
			Reason   string `json:"reason"`
		}
		if err = c.call(ctx, service, path, body, &accepted); err != nil || !accepted.Accepted {
			if err == nil {
				err = fmt.Errorf("G1 refused task: %s", accepted.Reason)
			}
			fail(err)
			return
		}
		if service == "mapper" {
			lastBeat = time.Now()
		}
		for {
			timer := time.NewTimer(400 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				fail(ctx.Err())
				return
			case <-timer.C:
			}
			p, m, err = c.states(ctx)
			if err == nil {
				err = g1Readiness(p, m, frame[0], frame[1], sha, false)
			}
			if err != nil || p.Epoch != epoch {
				if err == nil {
					err = errors.New("G1 odometry changed during task")
				}
				fail(err)
				return
			}
			if service == "door" {
				var status struct {
					Result *struct{ ID, Reason string } `json:"result"`
				}
				if err = c.call(ctx, "door", "/bi/state", nil, &status); err != nil {
					fail(err)
					return
				}
				if status.Result != nil && status.Result.ID == doorID {
					if status.Result.Reason != "arrived" {
						fail(fmt.Errorf("Doorway stopped: %s", status.Result.Reason))
						return
					}
					doorID = ""
					break
				}
				if err = c.call(ctx, "door", "/bi/renew", map[string]any{"id": doorID}, &accepted); err != nil || !accepted.Accepted {
					if err == nil {
						err = errors.New("Doorway supervision expired")
					}
					fail(err)
					return
				}
			} else {
				if m.Mode == "idle" {
					if kind == "fetch" && index == len(legs)-1 {
						if m.HaltReason == "pickup_started" {
							// The mapper has ended navigation and transferred control
							// to its installed pickup skill. Do not claim a grasp or
							// send a late navigation Stop across that handoff.
							started = false
							c.event(run, "handed_off", "Pickup started. Watch the robot; pickup completion has not been verified.")
							return
						}
						if m.HaltReason != "fetch_complete" && m.HaltReason != "picked_up" {
							fail(fmt.Errorf("Fetch ended without pickup confirmation: %s", m.HaltReason))
							return
						}
					} else if (m.HaltReason != "" && m.HaltReason != "arrived") || math.Hypot(m.X-target[0], m.Y-target[1]) > .3 {
						fail(fmt.Errorf("G1 stopped before its destination: %s", m.HaltReason))
						return
					}
					break
				}
				if err = c.call(ctx, "mapper", "/heartbeat", map[string]any{}, nil); err != nil {
					fail(err)
					return
				}
				lastBeat = time.Now()
			}
		}
	}
	c.event(run, "completed", "Task completed.")
}
