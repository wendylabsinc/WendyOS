// house-agent connects a local model to a simulated home and durable A2A robots.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/internal/cli/agentservice"
	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

//go:embed static/*
var web embed.FS

type config struct {
	listen, simulator, token, directory, model, baseURL string
	peers                                               map[string]chat.PeerSpec
}
type activity struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	Text string    `json:"text"`
	Tool string    `json:"tool,omitempty"`
}
type turn struct {
	ID     string  `json:"id"`
	Prompt string  `json:"prompt"`
	State  string  `json:"state"`
	Answer string  `json:"answer,omitempty"`
	Error  string  `json:"error,omitempty"`
	Checks []check `json:"checks,omitempty"`
}
type robot struct {
	service *agentservice.Service
	server  *http.Server
	client  *a2a.Client
	done    chan struct{}
}
type house struct {
	cfg            config
	http           *http.Client
	provider       chat.Provider
	mu             sync.Mutex
	operation      sync.Mutex
	turn           turn
	cancel         context.CancelFunc
	events         []activity
	robots         map[string]*robot
	ctx            context.Context
	shutdown       context.CancelFunc
	wg             sync.WaitGroup
	perception     *perception.Store
	recorder       houseRecorder
	recorded       uint64
	recordingError string
	cameraCaptures map[string]string
}

func loopbackOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return errors.New("require an HTTP loopback origin")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return errors.New("require a literal loopback address")
	}
	return nil
}
func newHouse(cfg config) (*house, error) {
	if err := loopbackOrigin(cfg.simulator); err != nil {
		return nil, err
	}
	if len(cfg.token) < 32 {
		return nil, errors.New("HOUSE_SIM_TOKEN must contain at least 32 characters")
	}
	if err := os.MkdirAll(cfg.directory, 0700); err != nil {
		return nil, err
	}
	temperature := 0.2
	provider, err := chat.NewProvider(chat.Config{Provider: "local", Model: cfg.model, BaseURL: cfg.baseURL, MaxTokens: 4096, LocalTemperature: &temperature})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &house{cfg: cfg, provider: provider, ctx: ctx, shutdown: cancel, robots: map[string]*robot{},
		http: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, turn: turn{State: "idle"}}
	for _, name := range []string{"helper", "vacuum"} {
		if err := h.openRobot(name); err != nil {
			h.close()
			return nil, err
		}
	}
	if err := h.openPerception(); err != nil {
		h.close()
		return nil, err
	}
	return h, nil
}
func (h *house) call(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.cfg.simulator+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := h.http.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	limit := int64(1 << 20)
	if path == "/vision/frame" {
		limit = 12 << 20 // A SensorLink JPEG of up to 8 MiB plus base64 and capture metadata.
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return errors.New("simulator response too large")
	}
	if response.StatusCode != 200 {
		return fmt.Errorf("simulator: %s", strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}
func (h *house) event(kind, text, tool string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, activity{At: time.Now().UTC(), Kind: kind, Text: text, Tool: tool})
	if len(h.events) > 200 {
		h.events = append([]activity(nil), h.events[len(h.events)-200:]...)
	}
}
func (h *house) openRobot(name string) error {
	if peer, ok := h.cfg.peers[name]; ok {
		client, err := peer.Client()
		if err != nil {
			return err
		}
		h.robots[name] = &robot{client: client}
		return nil
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	service, err := agentservice.Open(agentservice.Config{Name: "house-" + name, Profile: "device-control", Workspace: h.cfg.directory,
		TaskTimeoutSeconds: 100, MaxTasks: 200, Embodiment: &a2a.Embodiment{Kind: "simulated", RobotType: name}},
		filepath.Join(h.cfg.directory, "agents", name), func(ctx context.Context, prompt string) (string, error) { return h.runSkill(ctx, name, prompt) })
	if err != nil {
		listener.Close()
		return err
	}
	endpoint, token := "http://"+listener.Addr().String(), rand.Text()
	handler, err := service.Handler(endpoint, token)
	if err != nil {
		listener.Close()
		service.Close()
		return err
	}
	client, err := a2a.NewClient(endpoint, token)
	if err != nil {
		listener.Close()
		service.Close()
		return err
	}
	r := &robot{service: service, client: client, server: &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}, done: make(chan struct{})}
	h.robots[name] = r
	go func() { defer close(r.done); _ = service.Run(h.ctx) }()
	h.wg.Add(1)
	go func() { defer h.wg.Done(); _ = r.server.Serve(listener) }()
	return nil
}

type skillCommand struct {
	Action     string `json:"action"`
	Target     string `json:"target"`
	Generation string `json:"generation"`
	RequestID  string `json:"request_id"`
}

func (h *house) runSkill(ctx context.Context, name, prompt string) (string, error) {
	var command skillCommand
	decoder := json.NewDecoder(strings.NewReader(prompt))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&command); err != nil {
		return "", err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return "", errors.New("one command required")
	}
	if command.Action == "deliver" {
		return h.runDelivery(ctx, name, command)
	}
	var state map[string]any
	err := h.call(ctx, "POST", "/skill", map[string]any{"robot": name, "action": command.Action, "target": command.Target, "request_id": command.RequestID, "generation": command.Generation}, &state)
	if err != nil {
		return "", err
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, _ := state["state"].(string)
		if status == "completed" {
			raw, _ := json.Marshal(state)
			return string(raw), nil
		}
		if status == "failed" || status == "canceled" {
			return "", fmt.Errorf("skill %s: %v", status, state["error"])
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
		if err = h.call(ctx, "GET", "/tasks/"+url.PathEscape(command.RequestID), nil, &state); err != nil {
			return "", err
		}
	}
}

func (h *house) runDelivery(ctx context.Context, name string, command skillCommand) (string, error) {
	if name != "helper" || (command.Target != "living_room_dropoff" && command.Target != "kitchen_pickup") {
		return "", errors.New("only the helper can deliver the cup to a pickup or dropoff location")
	}
	var snapshot struct {
		Enabled    bool   `json:"enabled"`
		Generation string `json:"generation"`
		Cup        struct {
			Location string `json:"location"`
			HeldBy   string `json:"held_by"`
		} `json:"cup"`
	}
	if err := h.call(ctx, "GET", "/state", nil, &snapshot); err != nil {
		return "", err
	}
	if !snapshot.Enabled || snapshot.Generation != command.Generation {
		return "", errors.New("delivery command generation was revoked")
	}
	if snapshot.Cup.HeldBy == "" && snapshot.Cup.Location == command.Target {
		raw, _ := json.Marshal(map[string]any{"state": "completed", "result": snapshot})
		return string(raw), nil
	}
	steps := [][2]string{}
	if snapshot.Cup.HeldBy == "" {
		steps = append(steps, [2]string{"navigate", snapshot.Cup.Location}, [2]string{"pick", "cup"})
	} else if snapshot.Cup.HeldBy != name {
		return "", errors.New("another robot holds the cup")
	}
	steps = append(steps, [2]string{"navigate", command.Target}, [2]string{"place", command.Target})
	var result string
	for _, step := range steps {
		raw, _ := json.Marshal(skillCommand{Action: step[0], Target: step[1], Generation: command.Generation,
			RequestID: command.RequestID + "-" + step[0] + "-" + step[1]})
		var err error
		result, err = h.runSkill(ctx, name, string(raw))
		if err != nil {
			return "", err
		}
	}
	return result, nil
}
func (h *house) start(prompt string) (turn, error) {
	h.operation.Lock()
	defer h.operation.Unlock()
	if strings.TrimSpace(prompt) == "" || len(prompt) > 4000 {
		return turn{}, errors.New("request must contain 1..4000 characters")
	}
	h.mu.Lock()
	busy := h.turn.State == "working"
	h.mu.Unlock()
	if busy {
		return turn{}, errors.New("a request is running; stop it before starting another")
	}
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Minute)
	var started struct {
		Generation string `json:"generation"`
	}
	if err := h.call(ctx, "POST", "/start", map[string]any{}, &started); err != nil {
		cancel()
		return turn{}, err
	}
	t := turn{ID: uuid.NewString(), Prompt: prompt, State: "working"}
	h.mu.Lock()
	h.turn = t
	h.cancel = cancel
	h.mu.Unlock()
	h.event("request", prompt, "")
	h.wg.Add(1)
	go func() { defer h.wg.Done(); defer cancel(); h.runTurn(ctx, t.ID, prompt, started.Generation) }()
	return t, nil
}
func (h *house) runTurn(ctx context.Context, id, prompt, generation string) {
	tools := &houseTools{house: h, generation: generation, turnID: id}
	store, err := chat.NewMemoryStore(filepath.Join(h.cfg.directory, "memory"), h.cfg.directory, "simulated-house")
	var answer string
	var checks []check
	if err == nil {
		err = tools.prepare(ctx, prompt)
	}
	if err == nil {
		outcomes, _ := json.Marshal(tools.conditions)
		promptInstructions := instructions
		if len(tools.conditions) == 0 {
			promptInstructions = readInstructions
		}
		engine := chat.NewEngine(taskProvider{Provider: h.provider, tools: tools}, chat.NewMemoryTools(tools, store), promptInstructions+"\nPlanning is already complete for this request. Accepted outcomes: "+string(outcomes)+". Do not call house_plan again.")
		emit := func(event chat.Event) {
			if event.Type == "tool_start" && event.Call != nil {
				h.event("tool", string(event.Call.Arguments), event.Call.Name)
			}
			if event.Type == "tool_result" {
				h.event("result", event.Text, "")
			}
		}
		for attempt := 0; attempt < 3; attempt++ {
			err = engine.Turn(ctx, prompt, emit, func(context.Context, chat.ToolCall) (bool, error) { return true, nil })
			if err != nil {
				break
			}
			var verified bool
			checks, verified, err = tools.settle(ctx)
			if verified {
				break
			}
			prompt = verificationPrompt(checks, err)
			if err == nil {
				err = errors.New("requested outcomes are not verified; see sensor checks")
			}
		}
		for _, message := range engine.Messages() {
			if message.Role == "assistant" && len(message.ToolCalls) == 0 {
				answer = message.Content
			}
		}
	}
	// Serialize completion with stop/reset/start so stale cleanup cannot revoke
	// the next request's generation.
	h.operation.Lock()
	defer h.operation.Unlock()
	h.mu.Lock()
	current := h.turn.ID == id && h.turn.State == "working"
	h.mu.Unlock()
	if !current {
		return
	}
	cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
	if observed, _, verifyErr := tools.verify(cleanup); verifyErr == nil {
		checks = observed
	}
	cleanupErr := h.call(cleanup, "POST", "/stop", map[string]any{}, nil)
	done()
	if err == nil && cleanupErr != nil {
		err = fmt.Errorf("could not revoke completed request commands: %w", cleanupErr)
	}
	if len(tools.facts) > 0 {
		answer = strings.Join(tools.facts, "\n")
		if tools.published && !tools.deployed {
			answer += "\nThe app container has not been deployed."
		}
	}
	h.mu.Lock()
	if h.turn.ID == id && h.turn.State == "working" {
		h.turn.State = "completed"
		h.turn.Answer = answer
		h.turn.Checks = checks
		if err != nil {
			h.turn.State = "failed"
			h.turn.Error = err.Error()
		}
	}
	h.mu.Unlock()
	if err != nil {
		h.event("error", err.Error(), "")
	} else {
		h.event("answer", answer, "")
	}
}
func (h *house) stop() error {
	h.operation.Lock()
	defer h.operation.Unlock()
	return h.stopLocked()
}
func (h *house) stopLocked() error {
	h.mu.Lock()
	if h.cancel != nil {
		h.cancel()
	}
	if h.turn.State == "working" {
		h.turn.State = "canceled"
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := h.call(ctx, "POST", "/stop", map[string]any{}, nil)
	for _, r := range h.robots {
		if r.service != nil {
			for _, task := range r.service.Tasks() {
				if !a2a.Terminal(task.Status.State) {
					_, _ = r.service.Cancel(task.ID)
				}
			}
		}
	}
	h.event("stop", "Stop requested; pending model commands revoked.", "")
	return err
}
func (h *house) reset(ctx context.Context) (any, error) {
	h.operation.Lock()
	defer h.operation.Unlock()
	if err := h.stopLocked(); err != nil {
		return nil, err
	}
	var result any
	err := h.call(ctx, "POST", "/reset", map[string]any{}, &result)
	if err == nil {
		h.mu.Lock()
		h.turn = turn{State: "idle"}
		h.mu.Unlock()
	}
	return result, err
}
func (h *house) close() {
	_ = h.stop()
	h.shutdown()
	for _, r := range h.robots {
		if r.server != nil {
			_ = r.server.Close()
		}
		r.client.Close()
	}
	h.wg.Wait()
	if h.perception != nil {
		_ = h.perception.Close()
	}
	for _, r := range h.robots {
		if r.done != nil {
			<-r.done
			_ = r.service.Close()
		}
	}
	h.http.CloseIdleConnections()
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func (h *house) handler() http.Handler {
	files, _ := fs.Sub(web, "static")
	static := http.FileServer(http.FS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		ip := net.ParseIP(host)
		if (host != "localhost" && (ip == nil || !ip.IsLoopback())) || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+r.Host) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeJSON(w, 403, map[string]string{"error": "same-origin loopback access required"})
			return
		}
		if r.Method == "GET" && (r.URL.Path == "/api/vision" || r.URL.Path == "/api/vision/frame" || r.URL.Path == "/api/site") {
			var state map[string]any
			if err := h.call(r.Context(), "GET", strings.TrimPrefix(r.URL.Path, "/api"), nil, &state); err != nil {
				writeJSON(w, 502, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, state)
			return
		}
		if r.Method == "GET" && (r.URL.Path == "/api/state" || r.URL.Path == "/api/app-state") {
			var state map[string]any
			if err := h.call(r.Context(), "GET", "/state", nil, &state); err != nil {
				writeJSON(w, 502, map[string]string{"error": err.Error()})
				return
			}
			if r.URL.Path == "/api/app-state" {
				public := map[string]any{}
				for _, key := range []string{"sensors", "appliances", "cup", "dirt", "robots"} {
					public[key] = state[key]
				}
				writeJSON(w, 200, public)
				return
			}
			h.mu.Lock()
			state["request"] = h.turn
			state["activity"] = append([]activity(nil), h.events...)
			state["recording"] = map[string]any{"acknowledged": h.recorded, "error": h.recordingError, "agent_socket": h.recorder.sockets != ""}
			h.mu.Unlock()
			state["model"] = h.cfg.model
			state["apps"] = h.apps()
			state["inference_url"] = h.cfg.baseURL
			state["transport"] = "A2A 1.0 authenticated loopback"
			if len(h.cfg.peers) > 0 {
				state["transport"] = "A2A 1.0 configured peers"
			}
			writeJSON(w, 200, state)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/api/timeline" {
			page, err := h.perception.Timeline(perception.TimelineQuery{Origin: "simulated", From: time.Now().Add(-24 * time.Hour), Until: time.Now(), Limit: 100})
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 200, page)
			}
			return
		}
		if r.Method == "POST" {
			r.Body = http.MaxBytesReader(w, r.Body, 8192)
			var body struct {
				Prompt string `json:"prompt"`
			}
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
				writeJSON(w, 400, map[string]string{"error": "invalid request"})
				return
			}
			var result any
			var err error
			switch r.URL.Path {
			case "/api/vision/train", "/api/vision/calibration/start", "/api/vision/calibration/solve", "/api/vision/calibration/cancel", "/api/vision/references/build":
				var training map[string]any
				err = h.call(r.Context(), "POST", strings.TrimPrefix(r.URL.Path, "/api"), map[string]any{}, &training)
				result = training
			case "/api/request":
				result, err = h.start(body.Prompt)
			case "/api/stop":
				err = h.stop()
				result = map[string]bool{"stopped": err == nil}
			case "/api/reset":
				result, err = h.reset(r.Context())
			default:
				writeJSON(w, 404, map[string]string{"error": "not found"})
				return
			}
			if err != nil {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 200, result)
			}
			return
		}
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/apps/") {
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/apps/"), "/")
			if len(parts) != 2 || parts[1] != "index.html" || !regexp.MustCompile(`^[a-z][a-z0-9-]{0,80}$`).MatchString(parts[0]) {
				http.NotFound(w, r)
				return
			}
			root, err := os.OpenRoot(filepath.Join(h.cfg.directory, "apps"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer root.Close()
			file, err := root.Open(parts[0] + "/index.html")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer file.Close()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.Copy(w, io.LimitReader(file, 65536))
			return
		}
		if r.Method == "GET" {
			static.ServeHTTP(w, r)
			return
		}
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	})
}
func main() {
	var cfg config
	var peersFile string
	flag.StringVar(&cfg.listen, "listen", "127.0.0.1:8956", "Loopback browser address")
	flag.StringVar(&cfg.simulator, "simulator", "http://127.0.0.1:8955", "Private simulator origin")
	flag.StringVar(&cfg.directory, "state-dir", "/tmp/wendy-house-state", "Persistent agent state and generated apps")
	flag.StringVar(&cfg.model, "model", os.Getenv("HOUSE_MODEL"), "Local tool-calling model name")
	flag.StringVar(&cfg.baseURL, "base-url", "http://127.0.0.1:11434/v1", "Model API root")
	flag.StringVar(&peersFile, "peers", "", "Optional Wendy A2A peer configuration")
	flag.Parse()
	cfg.token = os.Getenv("HOUSE_SIM_TOKEN")
	if err := loopbackOrigin("http://" + cfg.listen); err != nil {
		log.Fatal(err)
	}
	var err error
	cfg.peers, err = chat.LoadPeers(peersFile)
	if err != nil {
		log.Fatal(err)
	}
	h, err := newHouse(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer h.close()
	server := &http.Server{Addr: cfg.listen, Handler: h.handler(), ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); _ = server.Close() }()
	log.Printf("House demo http://%s; model %s", cfg.listen, cfg.model)
	if err = server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print(err)
	}
}
