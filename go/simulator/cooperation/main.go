// cooperation runs deterministic simulated-robot tasks through production Wendy
// A2A services. All simulator and agent sockets are restricted to loopback.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/internal/cli/agentservice"
	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}
type Bounds struct {
	XMin float64 `json:"xmin"`
	XMax float64 `json:"xmax"`
	YMin float64 `json:"ymin"`
	YMax float64 `json:"ymax"`
}
type Config struct {
	SensorMode     bool     `json:"sensor_mode"`
	MissionMode    string   `json:"mission_mode"`
	Listen         string   `json:"listen"`
	SimulatorURL   string   `json:"simulator_url"`
	StateDir       string   `json:"state_dir"`
	Robots         []string `json:"robots"`
	Bounds         Bounds   `json:"bounds"`
	Clear          Point    `json:"clear"`
	Standoff       float64  `json:"standoff"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

func defaults() Config {
	return Config{MissionMode: "two_go2", Listen: "127.0.0.1:8906", SimulatorURL: "http://127.0.0.1:8905", StateDir: "/tmp/wendy-go2-cooperation-state", Robots: []string{"scout", "inspector"}, Bounds: Bounds{-4, 4, -3, 3}, Clear: Point{-2, -1}, Standoff: .8, TimeoutSeconds: 180}
}
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func (b Bounds) contains(p Point) bool {
	return finite(p.X) && finite(p.Y) && p.X >= b.XMin && p.X <= b.XMax && p.Y >= b.YMin && p.Y <= b.YMax
}
func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}
func loopbackURL(raw string) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || u == nil || u.Scheme != "http" || !loopback(u.Hostname()) || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil, errors.New("simulator must be an HTTP loopback origin")
	}
	if u.Hostname() == "localhost" {
		u.Host = net.JoinHostPort("127.0.0.1", u.Port())
		if u.Port() == "" {
			u.Host = "127.0.0.1"
		}
	}
	return u, nil
}
func (c Config) mode() string {
	if c.MissionMode == "air_ground" {
		return "air_ground"
	}
	return "two_go2"
}
func (c Config) robotType(id string) string {
	if c.mode() == "air_ground" && id == c.Robots[0] {
		return "drone"
	}
	return "go2"
}
func (c Config) deviceID(id string) string {
	scope := "wendy-local-simulator/"
	if c.mode() == "air_ground" {
		scope += "air_ground/"
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(scope+id)).String()
}
func (c Config) validate() error {
	if c.MissionMode != "" && c.MissionMode != "two_go2" && c.MissionMode != "air_ground" {
		return errors.New("mission_mode must be two_go2 or air_ground")
	}
	if c.SensorMode && c.mode() != "air_ground" {
		return errors.New("sensor_mode requires air_ground mission")
	}
	if _, err := loopbackURL(c.SimulatorURL); err != nil {
		return err
	}
	h, p, e := net.SplitHostPort(c.Listen)
	if e != nil || !loopback(h) {
		return errors.New("listen must be a loopback host:port")
	}
	n, e := strconv.Atoi(p)
	if e != nil || n < 0 || n > 65535 {
		return errors.New("invalid listen port")
	}
	if c.StateDir == "" || len(c.Robots) < 2 || len(c.Robots) > 8 || c.TimeoutSeconds < 5 || c.TimeoutSeconds > 180 {
		return errors.New("require state directory, 2..8 robots and 5..180 second timeout")
	}
	if !finite(c.Bounds.XMin) || !finite(c.Bounds.XMax) || !finite(c.Bounds.YMin) || !finite(c.Bounds.YMax) || c.Bounds.XMin >= c.Bounds.XMax || c.Bounds.YMin >= c.Bounds.YMax || c.Bounds.XMax-c.Bounds.XMin > 20 || c.Bounds.YMax-c.Bounds.YMin > 20 || !c.Bounds.contains(c.Clear) || !finite(c.Standoff) || c.Standoff < .5 || c.Standoff > 2 {
		return errors.New("invalid bounded simulation workspace")
	}
	seen := map[string]bool{}
	for _, id := range c.Robots {
		if !regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`).MatchString(id) || seen[id] {
			return errors.New("robot names must be distinct bounded lowercase IDs")
		}
		seen[id] = true
	}
	return nil
}

type Event struct {
	Sequence  uint64    `json:"sequence"`
	Time      time.Time `json:"time"`
	Kind      string    `json:"kind"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	MissionID string    `json:"mission_id,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	Message   string    `json:"message"`
	Data      any       `json:"data,omitempty"`
}
type Mission struct {
	Mode       string     `json:"mission_mode"`
	ID         string     `json:"id,omitempty"`
	State      string     `json:"state"`
	Phase      string     `json:"phase"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Generation string     `json:"generation,omitempty"`
}
type command struct {
	MissionID  string          `json:"mission_id"`
	RequestID  string          `json:"request_id"`
	Generation string          `json:"generation"`
	Action     string          `json:"action"`
	Target     *Point          `json:"target,omitempty"`
	Evidence   json.RawMessage `json:"evidence,omitempty"`
}
type simTask struct {
	TaskID string          `json:"task_id"`
	State  string          `json:"state"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}
type simRequest struct {
	Target         *Point          `json:"target,omitempty"`
	Evidence       json.RawMessage `json:"evidence,omitempty"`
	Action         string          `json:"action"`
	X              *float64        `json:"x,omitempty"`
	Y              *float64        `json:"y,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	Generation     string          `json:"generation"`
	RequestID      string          `json:"request_id"`
}
type robotAgent struct {
	id       string
	service  *agentservice.Service
	server   *http.Server
	listener net.Listener
	client   *a2a.Client
	url      string
	tokenEnv string
	done     chan struct{}
}
type Coordinator struct {
	cfg           Config
	simulator     *url.URL
	http          *http.Client
	proxy         *httputil.ReverseProxy
	mu            sync.Mutex
	operationMu   sync.Mutex
	mission       Mission
	missionCtx    context.Context
	missionCancel context.CancelFunc
	events        []Event
	eventSequence uint64
	agents        map[string]*robotAgent
	peers         map[string]chat.PeerSpec
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
}

func NewCoordinator(cfg Config) (*Coordinator, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	base, _ := loopbackURL(cfg.SimulatorURL)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	c := &Coordinator{cfg: cfg, simulator: base, http: &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, mission: Mission{Mode: cfg.mode(), State: "idle", Phase: "awaiting explicit Start"}, agents: map[string]*robotAgent{}, peers: map[string]chat.PeerSpec{}, ctx: ctx, cancel: cancel}
	c.proxy = httputil.NewSingleHostReverseProxy(base)
	c.proxy.Transport = tr
	c.proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, e error) {
		writeJSON(w, 502, map[string]any{"error": "simulator unavailable"})
	}
	for _, id := range cfg.Robots {
		directory := filepath.Join(cfg.StateDir, id)
		if err := os.MkdirAll(directory, 0700); err != nil {
			c.Close()
			return nil, err
		}
		service, err := agentservice.Open(agentservice.Config{Name: id, Profile: "device-control", Workspace: directory, Device: "simulated:" + id, Embodiment: &a2a.Embodiment{Kind: "simulated", RobotType: cfg.robotType(id), DeviceID: cfg.deviceID(id)}, TaskTimeoutSeconds: cfg.TimeoutSeconds, MaxTasks: 200}, directory, func(runCtx context.Context, prompt string) (string, error) { return c.runRobot(runCtx, id, prompt) })
		if err != nil {
			c.Close()
			return nil, err
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			service.Close()
			c.Close()
			return nil, err
		}
		endpoint := "http://" + listener.Addr().String()
		token := rand.Text()
		handler, err := service.Handler(endpoint, token)
		if err != nil {
			listener.Close()
			service.Close()
			c.Close()
			return nil, err
		}
		client, err := a2a.NewClientWithOptions(endpoint, token, a2a.ClientOptions{Direct: true})
		if err != nil {
			listener.Close()
			service.Close()
			c.Close()
			return nil, err
		}
		agent := &robotAgent{id: id, service: service, listener: listener, client: client, url: endpoint, done: make(chan struct{}), server: &http.Server{Handler: handler, ReadHeaderTimeout: 2 * time.Second, IdleTimeout: 10 * time.Second}}
		c.agents[id] = agent
		tokenEnv := "WENDY_SIM_A2A_" + strings.ReplaceAll(uuid.NewString(), "-", "_")
		if err := os.Setenv(tokenEnv, token); err != nil {
			c.Close()
			return nil, err
		}
		agent.tokenEnv = tokenEnv
		c.peers[id] = chat.PeerSpec{URL: endpoint, TokenEnv: tokenEnv, Description: "Simulated " + cfg.robotType(id) + "; deterministic bounded task runner, no language model"}
		c.wg.Add(2)
		go func() { defer c.wg.Done(); defer close(agent.done); _ = agent.service.Run(ctx) }()
		go func() { defer c.wg.Done(); _ = agent.server.Serve(listener) }()
	}
	// Starting the helper cannot resume a previous mission or leftover simulated motion.
	stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if err := c.simCall(stopCtx, "POST", "/api/stop", map[string]any{}, nil); err != nil {
		c.Close()
		return nil, fmt.Errorf("initial simulator Stop: %w", err)
	}
	c.event("ready", "coordinator", "", "", "", "Independent durable A2A agents ready; deterministic simulation only", nil)
	return c, nil
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func decode(r *http.Request, value any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, 16385))
	d.DisallowUnknownFields()
	if e := d.Decode(value); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("expected one bounded JSON object")
	}
	return nil
}
func (c *Coordinator) event(kind, from, to, missionID, taskID, message string, data any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eventSequence++
	c.events = append(c.events, Event{c.eventSequence, time.Now().UTC(), kind, from, to, missionID, taskID, message, data})
	if len(c.events) > 1000 {
		c.events = append([]Event(nil), c.events[len(c.events)-1000:]...)
	}
}
func (c *Coordinator) snapshot() Mission { c.mu.Lock(); defer c.mu.Unlock(); return c.mission }
func (c *Coordinator) phase(id, phase string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mission.ID == id && c.mission.State == "running" {
		c.mission.Phase = phase
	}
}
func (c *Coordinator) simCall(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, e := json.Marshal(input)
		if e != nil {
			return e
		}
		body = bytes.NewReader(data)
	}
	r, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.simulator.String(), "/")+path, body)
	if e != nil {
		return e
	}
	r.Header.Set("Content-Type", "application/json")
	response, e := c.http.Do(r)
	if e != nil {
		return e
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if e != nil {
		return e
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("simulator HTTP %d: %.300s", response.StatusCode, raw)
	}
	if output != nil {
		return json.Unmarshal(raw, output)
	}
	return nil
}
func (c *Coordinator) active(cmd command) (context.Context, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mission.State != "running" || c.mission.ID != cmd.MissionID || c.mission.Generation != cmd.Generation || c.missionCtx == nil {
		return nil, errors.New("mission authority expired or revoked")
	}
	return c.missionCtx, nil
}
func (c *Coordinator) runSim(ctx context.Context, robot string, cmd command, action string, point *Point) (simTask, error) {
	if _, err := c.active(cmd); err != nil {
		return simTask{}, err
	}
	if point != nil && !c.cfg.Bounds.contains(*point) {
		return simTask{}, errors.New("task exceeds configured world bounds")
	}
	req := simRequest{Action: action, TimeoutSeconds: c.cfg.TimeoutSeconds, Generation: cmd.Generation, RequestID: cmd.RequestID + "/" + action}
	if action == "investigate" {
		req.Target, req.Evidence = cmd.Target, cmd.Evidence
	}
	if point != nil {
		req.X = &point.X
		req.Y = &point.Y
	}
	path := "/api/robots/" + robot + "/task"
	var task simTask
	if err := c.simCall(ctx, "POST", path, req, &task); err != nil {
		return task, err
	}
	if task.TaskID == "" || len(task.TaskID) > 128 || strings.ContainsAny(task.TaskID, "/\\?#") {
		return task, errors.New("invalid simulator task ID")
	}
	c.event("sim_task", robot, "simulator", cmd.MissionID, task.TaskID, action, req)
	taskPath := path + "/" + url.PathEscape(task.TaskID)
	defer func() {
		if ctx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = c.simCall(cancelCtx, "POST", taskPath+"/cancel", map[string]any{}, nil)
		}
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		switch task.State {
		case "succeeded", "completed":
			c.event("sim_result", "simulator", robot, cmd.MissionID, task.TaskID, action+" completed", task.Result)
			return task, nil
		case "failed", "cancelled", "canceled":
			return task, fmt.Errorf("simulator %s: %s", task.State, task.Error)
		}
		select {
		case <-ctx.Done():
			return task, ctx.Err()
		case <-tick.C:
			if err := c.simCall(ctx, "GET", taskPath, nil, &task); err != nil {
				return task, err
			}
		}
	}
}
func (c *Coordinator) submit(ctx context.Context, from, to string, cmd command) (a2a.Task, error) {
	if _, err := c.active(cmd); err != nil {
		return a2a.Task{}, err
	}
	raw, _ := json.Marshal(cmd)
	req := a2a.SendRequest{Message: a2a.Message{MessageID: cmd.RequestID, ContextID: cmd.MissionID, Role: "ROLE_USER", Parts: []a2a.Part{{Text: string(raw)}}}}
	req.Configuration.ReturnImmediately = true
	req.Metadata = map[string]any{a2a.DelegationDepthKey: a2a.DelegationDepth(ctx) + 1}
	response, err := c.agents[to].client.Send(ctx, req)
	if err != nil {
		return a2a.Task{}, err
	}
	if response.Task == nil {
		return a2a.Task{}, errors.New("A2A peer returned no task")
	}
	c.event("a2a_send", from, to, cmd.MissionID, response.Task.ID, "A2A task accepted", map[string]any{"message_id": cmd.RequestID, "command": cmd})
	return *response.Task, nil
}
func (c *Coordinator) waitPeer(ctx context.Context, from, to string, task a2a.Task, missionID string) (a2a.Task, error) {
	defer func() {
		if ctx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = c.agents[to].client.Cancel(cancelCtx, task.ID)
		}
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if a2a.Terminal(task.Status.State) {
			c.event("a2a_result", to, from, missionID, task.ID, task.Status.State, task)
			if task.Status.State != a2a.Completed {
				return task, fmt.Errorf("peer %s ended %s", to, task.Status.State)
			}
			return task, nil
		}
		select {
		case <-ctx.Done():
			return task, ctx.Err()
		case <-tick.C:
			var err error
			task, err = c.agents[to].client.Get(ctx, task.ID)
			if err != nil {
				return task, err
			}
		}
	}
}

// Air/ground handoffs must carry acquisition evidence from the currently armed
// simulation epoch. This is a synthetic sensor fixture, not image recognition.
func (c *Coordinator) validateAirEvidence(ctx context.Context, cmd command, raw json.RawMessage) error {
	var evidence struct {
		Epoch         *int64      `json:"epoch"`
		SimulationNS  *int64      `json:"simulation_ns"`
		Sensor        string      `json:"sensor"`
		FrameRecordID string      `json:"frame_record_id"`
		PoseRecordID  string      `json:"pose_record_id"`
		Covariance    [][]float64 `json:"covariance_xy"`
	}
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence.Epoch == nil || evidence.SimulationNS == nil || *evidence.Epoch < 0 || *evidence.SimulationNS < 0 || strings.TrimSpace(evidence.Sensor) == "" || len(evidence.Sensor) > 512 {
		return errors.New("air-ground evidence requires bounded sensor identity, simulation epoch and acquisition timestamp")
	}
	if c.cfg.SensorMode {
		v := evidence.Covariance
		if evidence.FrameRecordID == "" || evidence.PoseRecordID == "" || len(v) != 2 || len(v[0]) != 2 || len(v[1]) != 2 {
			return errors.New("sensor evidence requires camera/pose record references and XY covariance")
		}
		if !finite(v[0][0]) || !finite(v[0][1]) || !finite(v[1][0]) || !finite(v[1][1]) || v[0][0] <= 0 || v[1][1] <= 0 || v[0][0] > .04 || v[1][1] > .04 || math.Abs(v[0][1]-v[1][0]) > 1e-8 || v[0][0]*v[1][1]-v[0][1]*v[1][0] <= 0 {
			return errors.New("sensor evidence covariance is invalid or too uncertain")
		}
	}
	var current struct {
		Epoch      *int64   `json:"epoch"`
		Time       *float64 `json:"time"`
		Generation string   `json:"generation"`
	}
	if err := c.simCall(ctx, "GET", "/api/state", nil, &current); err != nil {
		return err
	}
	if current.Epoch == nil || current.Time == nil || !finite(*current.Time) || *current.Time < 0 || *current.Time > 1e9 || current.Generation != cmd.Generation || *current.Epoch != *evidence.Epoch {
		return errors.New("air-ground evidence does not belong to the current armed simulation epoch")
	}
	age := *current.Time - float64(*evidence.SimulationNS)/1e9
	if age < -.1 || age > 5 {
		return errors.New("air-ground evidence is stale or future-dated")
	}
	return nil
}
func (c *Coordinator) runRobot(ctx context.Context, robot, prompt string) (string, error) {
	var cmd command
	d := json.NewDecoder(strings.NewReader(prompt))
	d.DisallowUnknownFields()
	if err := d.Decode(&cmd); err != nil {
		return "", err
	}
	if d.Decode(new(any)) != io.EOF {
		return "", errors.New("invalid task command")
	}
	missionCtx, err := c.active(cmd)
	if err != nil {
		return "", err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(missionCtx, cancel)
	defer stop()
	if cmd.Action == "inspect" && robot == c.cfg.Robots[1] {
		if cmd.Target == nil || !c.cfg.Bounds.contains(*cmd.Target) || len(cmd.Evidence) == 0 {
			return "", errors.New("inspection requires bounded target and scout evidence")
		}
		if c.cfg.mode() == "air_ground" {
			if err := c.validateAirEvidence(runCtx, cmd, cmd.Evidence); err != nil {
				return "", err
			}
		}
		var result simTask
		if c.cfg.SensorMode {
			result, err = c.runSim(runCtx, robot, cmd, "investigate", nil)
		} else {
			goal := Point{cmd.Target.X - c.cfg.Standoff, cmd.Target.Y}
			if _, err = c.runSim(runCtx, robot, cmd, "goto", &goal); err != nil {
				return "", err
			}
			result, err = c.runSim(runCtx, robot, cmd, "inspect", &goal)
		}
		if err != nil {
			return "", err
		}
		if c.cfg.mode() == "air_ground" {
			var verification struct {
				Target      *Point          `json:"target"`
				Observation json.RawMessage `json:"observation"`
			}
			if err := json.Unmarshal(result.Result, &verification); err != nil || verification.Target == nil || !c.cfg.Bounds.contains(*verification.Target) || math.Hypot(verification.Target.X-cmd.Target.X, verification.Target.Y-cmd.Target.Y) > .3 {
				return "", errors.New("ground inspection did not confirm the reported target")
			}
			if err := c.validateAirEvidence(runCtx, cmd, verification.Observation); err != nil {
				return "", err
			}
		}
		raw, _ := json.Marshal(result)
		return string(raw), nil
	}
	if cmd.Action != "scout" || robot != c.cfg.Robots[0] {
		return "", errors.New("action is not assigned to this simulated robot")
	}
	if c.cfg.mode() == "air_ground" {
		c.phase(cmd.MissionID, "Air Scout surveying with simulated sensors")
	} else {
		c.phase(cmd.MissionID, "Scout searching with simulated sensors")
	}
	scan, err := c.runSim(runCtx, robot, cmd, "search", nil)
	if err != nil {
		return "", err
	}
	var found struct {
		Target      *Point          `json:"target"`
		Observation json.RawMessage `json:"observation"`
	}
	if err = json.Unmarshal(scan.Result, &found); err != nil || found.Target == nil || !c.cfg.Bounds.contains(*found.Target) || len(found.Observation) == 0 {
		return "", errors.New("search produced no bounded measured target evidence")
	}
	if c.cfg.mode() == "air_ground" {
		if err := c.validateAirEvidence(runCtx, cmd, found.Observation); err != nil {
			return "", err
		}
	}
	peers := chat.DiscoverPeers(runCtx, map[string]chat.PeerSpec{c.cfg.Robots[1]: c.peers[c.cfg.Robots[1]]})
	if len(peers) != 1 || !peers[0].Reachable || peers[0].Embodiment.Kind != "simulated" || peers[0].Embodiment.RobotType != "go2" {
		return "", errors.New("inspector discovery did not confirm simulated Go2 embodiment")
	}
	c.event("discovery", robot, c.cfg.Robots[1], cmd.MissionID, "", "Scout discovered the Inspector A2A card", peers)
	handoff := command{MissionID: cmd.MissionID, RequestID: cmd.MissionID + "/inspector", Generation: cmd.Generation, Action: "inspect", Target: found.Target, Evidence: found.Observation}
	remote, err := c.submit(runCtx, robot, c.cfg.Robots[1], handoff)
	if err != nil {
		return "", err
	}
	var landing json.RawMessage
	if c.cfg.mode() == "air_ground" {
		c.phase(cmd.MissionID, "Go2 Inspector investigating; Air Scout returning to land")
		landed, err := c.runSim(runCtx, robot, cmd, "land", nil)
		if err != nil {
			return "", err
		}
		var confirmation struct {
			Landed       bool `json:"landed"`
			Acknowledged bool `json:"acknowledged"`
		}
		if err := json.Unmarshal(landed.Result, &confirmation); err != nil || !confirmation.Landed || !confirmation.Acknowledged {
			return "", errors.New("Air Scout landing was not confirmed and acknowledged")
		}
		landing = landed.Result
		c.event("landing_confirmed", robot, c.cfg.Robots[1], cmd.MissionID, landed.TaskID, "Air Scout landed on its safe pad", landing)
	} else {
		c.phase(cmd.MissionID, "Inspector approaching reported target; Scout clearing aisle")
		if _, err = c.runSim(runCtx, robot, cmd, "goto", &c.cfg.Clear); err != nil {
			return "", err
		}
		c.event("aisle_clear", robot, c.cfg.Robots[1], cmd.MissionID, "", "Scout returned to its clear point", c.cfg.Clear)
	}
	inspected, err := c.waitPeer(runCtx, robot, c.cfg.Robots[1], remote, cmd.MissionID)
	if err != nil {
		return "", err
	}
	raw, _ := json.Marshal(map[string]any{"target": found.Target, "scout_evidence": found.Observation, "inspection_task": inspected.ID, "inspection": inspected.Artifacts, "landing": landing})
	return string(raw), nil
}
func (c *Coordinator) Start() (Mission, error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	if c.snapshot().State == "running" {
		return c.snapshot(), errors.New("mission already running")
	}
	if c.ctx.Err() != nil {
		return c.snapshot(), errors.New("coordinator closing")
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Duration(c.cfg.TimeoutSeconds)*time.Second)
	var armed struct {
		Generation string `json:"generation"`
	}
	if err := c.simCall(ctx, "POST", "/api/start", map[string]any{}, &armed); err != nil {
		cancel()
		return c.snapshot(), err
	}
	if armed.Generation == "" {
		cancel()
		return c.snapshot(), errors.New("simulator did not return a mission generation")
	}
	id := uuid.NewString()
	c.mu.Lock()
	c.mission = Mission{Mode: c.cfg.mode(), ID: id, State: "running", Phase: "delegating to Scout", StartedAt: time.Now().UTC(), Generation: armed.Generation}
	c.missionCtx = ctx
	c.missionCancel = cancel
	c.mu.Unlock()
	c.event("mission_start", "operator", "coordinator", id, "", "Explicit Start: deterministic two-robot mission; no LLM", map[string]any{"mission_mode": c.cfg.mode()})
	cmd := command{MissionID: id, RequestID: id + "/scout", Generation: armed.Generation, Action: "scout"}
	task, err := c.submit(ctx, "coordinator", c.cfg.Robots[0], cmd)
	if err != nil {
		cancel()
		c.finishLocked(id, err)
		return c.snapshot(), err
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		_, err := c.waitPeer(ctx, "coordinator", c.cfg.Robots[0], task, id)
		c.finish(id, err)
		cancel()
	}()
	return c.snapshot(), nil
}
func (c *Coordinator) finish(id string, err error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	c.finishLocked(id, err)
}
func (c *Coordinator) finishLocked(id string, err error) {
	c.mu.Lock()
	if c.mission.ID != id || c.mission.State != "running" {
		c.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	c.mission.FinishedAt = &now
	if err == nil {
		c.mission.State = "completed"
		c.mission.Phase = "Inspector confirmed target; Scout clear"
		if c.cfg.mode() == "air_ground" {
			c.mission.Phase = "Go2 confirmed target; Air Scout landing confirmed"
		}
	} else {
		c.mission.State = "failed"
		c.mission.Error = err.Error()
		c.mission.Phase = "mission ended"
	}
	if c.missionCancel != nil {
		c.missionCancel()
	}
	c.mu.Unlock()
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopErr := c.simCall(stopCtx, "POST", "/api/stop", map[string]any{}, nil)
	if stopErr != nil {
		c.mu.Lock()
		c.mission.State = "failed"
		c.mission.Error = "Simulator Stop unconfirmed: " + stopErr.Error()
		c.mission.Phase = "Mission ended; simulator Stop unconfirmed"
		c.mu.Unlock()
	}
	c.event("mission_end", "coordinator", "", id, "", c.snapshot().State, map[string]any{"error": fmt.Sprint(err), "stop_error": fmt.Sprint(stopErr)})
}
func (c *Coordinator) Stop() Mission {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	c.mu.Lock()
	id := c.mission.ID
	if c.missionCancel != nil {
		c.missionCancel()
	}
	now := time.Now().UTC()
	c.mission.State = "stopped"
	c.mission.Phase = "Stop revoked mission and robot commands"
	c.mission.FinishedAt = &now
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	outcomes := map[string]any{}
	// Revoke the simulator generation first, including unacknowledged submissions.
	err := c.simCall(ctx, "POST", "/api/stop", map[string]any{}, nil)
	outcomes["simulator"] = fmt.Sprint(err)
	if err != nil {
		c.mu.Lock()
		c.mission.Error = "Simulator Stop unconfirmed: " + err.Error()
		c.mission.Phase = "Mission revoked; simulator Stop unconfirmed"
		c.mu.Unlock()
	}
	for id, agent := range c.agents {
		for _, task := range agent.service.Tasks() {
			if !a2a.Terminal(task.Status.State) {
				_, e := agent.service.Cancel(task.ID)
				outcomes[id+"/"+task.ID] = fmt.Sprint(e)
			}
		}
	}
	c.event("stop", "operator", "all", id, "", "All mission authority revoked", outcomes)
	return c.snapshot()
}
func (c *Coordinator) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !loopback(host) {
			writeJSON(w, 403, map[string]any{"error": "loopback Host required"})
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			writeJSON(w, 403, map[string]any{"error": "same-origin requests only"})
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeJSON(w, 403, map[string]any{"error": "cross-site requests rejected"})
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/mission":
			writeJSON(w, 200, c.snapshot())
		case r.Method == "GET" && r.URL.Path == "/api/events":
			after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
			c.mu.Lock()
			events := []Event{}
			for _, event := range c.events {
				if event.Sequence > after {
					events = append(events, event)
				}
			}
			last := c.eventSequence
			c.mu.Unlock()
			writeJSON(w, 200, map[string]any{"events": events, "last_sequence": last})
		case r.Method == "GET" && r.URL.Path == "/api/agents":
			discovered := chat.DiscoverPeers(r.Context(), c.peers)
			agents := []map[string]any{}
			for _, peer := range discovered {
				agents = append(agents, map[string]any{"id": peer.Peer, "url": peer.URL, "embodiment": peer.Embodiment, "reachable": peer.Reachable, "error": peer.Error, "tasks": c.agents[peer.Peer].service.Tasks(), "planner": "deterministic; no LLM"})
			}
			writeJSON(w, 200, map[string]any{"agents": agents})
		case r.Method == "POST" && (r.URL.Path == "/api/mission/start" || r.URL.Path == "/api/mission/stop" || r.URL.Path == "/api/mission"):
			var req struct {
				Action string `json:"action"`
			}
			if err := decode(r, &req); err != nil {
				writeJSON(w, 400, map[string]any{"error": err.Error()})
				return
			}
			if strings.HasSuffix(r.URL.Path, "/start") {
				req.Action = "start"
			}
			if strings.HasSuffix(r.URL.Path, "/stop") {
				req.Action = "stop"
			}
			switch req.Action {
			case "start":
				mission, err := c.Start()
				if err != nil {
					writeJSON(w, 409, map[string]any{"error": err.Error(), "mission": mission})
				} else {
					writeJSON(w, 202, mission)
				}
			case "stop":
				writeJSON(w, 200, c.Stop())
			default:
				writeJSON(w, 400, map[string]any{"error": "action must be start or stop"})
			}
		case r.Method == "POST" && r.URL.Path == "/api/reset":
			c.Stop()
			var result any
			if err := c.simCall(r.Context(), "POST", "/api/reset", map[string]any{}, &result); err != nil {
				writeJSON(w, 502, map[string]any{"error": err.Error()})
			} else {
				writeJSON(w, 200, result)
			}
		case r.Method == "GET":
			c.proxy.ServeHTTP(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "mutation requires the bounded mission API"})
		}
	})
}
func (c *Coordinator) Close() {
	if c.cancel == nil {
		return
	}
	c.cancel()
	c.Stop()
	for _, agent := range c.agents {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = agent.server.Shutdown(ctx)
		cancel()
	}
	c.wg.Wait()
	for _, agent := range c.agents {
		agent.client.Close()
		_ = os.Unsetenv(agent.tokenEnv)
		_ = agent.service.Close()
	}
	c.http.CloseIdleConnections()
}
func main() {
	file := flag.String("config", "", "optional JSON config")
	flag.Parse()
	cfg := defaults()
	if *file != "" {
		f, e := os.Open(*file)
		if e != nil {
			log.Fatal(e)
		}
		d := json.NewDecoder(io.LimitReader(f, 65537))
		d.DisallowUnknownFields()
		e = d.Decode(&cfg)
		if e == nil && d.Decode(new(any)) != io.EOF {
			e = errors.New("configuration must be one bounded JSON object")
		}
		f.Close()
		if e != nil {
			log.Fatal(e)
		}
	}
	coordinator, e := NewCoordinator(cfg)
	if e != nil {
		log.Fatal(e)
	}
	defer coordinator.Close()
	server := &http.Server{Addr: cfg.Listen, Handler: coordinator.Handler(), ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 30 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		coordinator.Stop()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("simulated %s cooperation http://%s (deterministic planner; no physical devices)", cfg.mode(), cfg.Listen)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print(err)
	}
}
