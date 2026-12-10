package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

var appName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

func (h *house) createApp(ctx context.Context, name, title, brief string) (any, error) {
	name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
	if !appName.MatchString(name) {
		return nil, errors.New("app name must contain letters, numbers, hyphens or underscores")
	}
	messages := []chat.Message{
		{Role: "system", Content: `Write a complete compact single-file HTML app. Return only HTML, without Markdown fences or explanations. Use inline CSS and ordinary JavaScript. No external libraries, URLs, scripts, Chart.js, or code comments. Use plain DOM elements for charts. Listen for window.addEventListener('message', e => { if(e.data.type === 'house-state') render(e.data.state); }). The snapshot contains sensors.solar_watts, sensors.house_load_watts, sensors.living_room_temperature_c. Net surplus = solar_watts - house_load_watts. Compute chart scale with Math.max(1,solar,load). Show units and numeric values. Define all elements and functions you use. Keep the whole app below 1000 tokens.`},
		{Role: "user", Content: title + ": " + brief},
	}
	var lastError error
	for attempt := 0; attempt < 3; attempt++ {
		h.event("app", fmt.Sprintf("Writing %s, attempt %d.", title, attempt+1), "app_create")
		message, err := h.provider.Stream(ctx, messages, nil, func(string) {})
		if err != nil {
			return nil, err
		}
		source := strings.TrimSpace(message.Content)
		if strings.HasPrefix(source, "```") {
			if split := strings.IndexByte(source, '\n'); split >= 0 {
				source = strings.TrimSpace(strings.TrimSuffix(source[split+1:], "```"))
			}
		}
		var validation any
		err = h.call(ctx, "POST", "/validate-app", map[string]string{"html": source}, &validation)
		if err == nil {
			return h.publishApp(ctx, name, title, source)
		}
		lastError = err
		messages = append(messages, message, chat.Message{Role: "user", Content: "Repair the entire HTML. The check failed: " + err.Error() + ". Return only the corrected HTML."})
		h.event("app", "Repairing the app: "+err.Error(), "app_create")
	}
	return nil, fmt.Errorf("generated app did not pass JavaScript checks after three attempts: %w", lastError)
}

// Published programs are untrusted browser content. The viewer embeds them in
// an opaque-origin sandbox; their only house input is an explicit state message.
func (h *house) publishApp(ctx context.Context, name, title, source string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !appName.MatchString(name) || len(title) == 0 || len(title) > 100 || len(source) == 0 || len(source) > 65536 {
		return nil, errors.New("app requires a lowercase slug, 1..100 character title, and 1..65536 bytes of HTML")
	}
	digest := sha256.Sum256([]byte(source))
	version := hex.EncodeToString(digest[:])
	apps := filepath.Join(h.cfg.directory, "apps")
	if err := os.MkdirAll(apps, 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(apps)
	if err != nil {
		return nil, err
	}
	if len(entries) >= 20 {
		return nil, errors.New("generated app limit reached; retain or remove older app directories before generating more")
	}
	directory, err := os.MkdirTemp(apps, name+"-")
	if err != nil {
		return nil, err
	}
	port := 8970 + len(entries)
	id := filepath.Base(directory)
	manifest, _ := json.MarshalIndent(map[string]any{"appId": "dev.wendy.house.generated." + id, "version": "0.1.0", "platform": "linux",
		"entitlements": []any{map[string]any{"type": "network", "mode": "host"}, map[string]any{"type": "http", "port": port}},
		"readiness":    map[string]any{"tcpSocket": map[string]int{"port": port}, "timeoutSeconds": 30}}, "", "  ")
	for filename, content := range map[string]string{"index.html": source, "wendy.json": string(manifest),
		"server.py":  generatedServer,
		"Dockerfile": fmt.Sprintf("FROM python:3.12-slim\nWORKDIR /app\nCOPY index.html server.py /app/\nUSER 65534:65534\nEXPOSE %d\nCMD [\"python\", \"server.py\", \"%d\"]\n", port, port)} {
		mode := os.FileMode(0600)
		if filename == "index.html" || filename == "server.py" {
			mode = 0644
		}
		if err := os.WriteFile(filepath.Join(directory, filename), []byte(content), mode); err != nil {
			return nil, err
		}
	}
	metadata := map[string]any{"id": id, "name": name, "title": title, "sha256": version, "directory": directory, "port": port,
		"created_at":  time.Now().UTC().Format(time.RFC3339Nano),
		"preview_url": "/apps/" + filepath.Base(directory) + "/index.html", "status": "source_ready", "container_deployed": false}
	raw, _ := json.MarshalIndent(metadata, "", "  ")
	if err = os.WriteFile(filepath.Join(directory, "app.json"), raw, 0600); err != nil {
		return nil, err
	}
	h.event("app", fmt.Sprintf("Created %s. Source and container recipe saved.", title), "app_publish")
	return metadata, nil
}

// Only the coordinator has admin/build access. Generated programs receive a
// read-only snapshot through this fixed server and run in a browser sandbox.
const generatedServer = `import json, sys, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/app.html':
            data = Path('/app/index.html').read_bytes()
            kind = 'text/html; charset=utf-8'
            policy = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:"
        elif self.path == '/state':
            try:
                with urllib.request.urlopen('http://127.0.0.1:8956/api/app-state', timeout=2) as response:
                    data = response.read(65536)
            except OSError:
                self.send_error(503, 'House unavailable'); return
            kind, policy = 'application/json', "default-src 'none'"
        elif self.path == '/':
            data = b'''<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><title>Wendy app</title><style>body{margin:0}iframe{width:100%;height:100vh;border:0}</style><iframe src="/app.html" sandbox="allow-scripts" title="Generated house app"></iframe><script>async function update(){try{const r=await fetch('/state');if(r.ok)document.querySelector('iframe').contentWindow.postMessage({type:'house-state',state:await r.json()},'*')}catch(e){}}setInterval(update,1000);</script>'''
            kind, policy = 'text/html; charset=utf-8', "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-src 'self'"
        else:
            self.send_error(404); return
        self.send_response(200)
        self.send_header('Content-Type', kind)
        self.send_header('Content-Security-Policy', policy)
        self.send_header('Content-Length', str(len(data)))
        self.send_header('Cache-Control', 'no-store')
        self.end_headers(); self.wfile.write(data)
ThreadingHTTPServer(('127.0.0.1', int(sys.argv[1])), Handler).serve_forever()
`

type tailWriter struct{ data []byte }

func (w *tailWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.data = append(w.data, p...)
	if len(w.data) > 8192 {
		w.data = w.data[len(w.data)-8192:]
	}
	return n, nil
}

func (h *house) deployApp(ctx context.Context, id string) (any, error) {
	if os.Getenv("WENDY_AGENT_SOCKET") == "" {
		return nil, errors.New("container deployment requires the house app running on WendyOS with admin and build entitlements; this host preview saved source only")
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9-]{0,80}$`).MatchString(id) {
		return nil, errors.New("invalid generated app ID")
	}
	root, err := os.OpenRoot(filepath.Join(h.cfg.directory, "apps"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := root.ReadFile(id + "/app.json")
	if err != nil {
		return nil, err
	}
	var metadata map[string]any
	if err = json.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	portNumber, ok := metadata["port"].(float64)
	if !ok || portNumber < 8970 || portNumber > 8989 {
		return nil, errors.New("invalid generated app port")
	}
	port := int(portNumber)
	directory := filepath.Join(h.cfg.directory, "apps", id)
	if metadata["container_deployed"] != true {
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return nil, fmt.Errorf("generated app port is already in use: %w", err)
		}
		listener.Close()
		buildContext, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		// BuildKit and the model share the Jetson's RAM. Release the idle managed
		// model before building; Ollama loads it again for the next model turn.
		if os.Getenv("HOUSE_ON_DEVICE") == "1" {
			body, _ := json.Marshal(map[string]any{"model": h.cfg.model, "keep_alive": 0, "stream": false})
			request, _ := http.NewRequestWithContext(buildContext, "POST", strings.TrimSuffix(h.cfg.baseURL, "/v1")+"/api/generate", strings.NewReader(string(body)))
			request.Header.Set("Content-Type", "application/json")
			response, err := h.http.Do(request)
			if err != nil {
				return nil, fmt.Errorf("release local inference memory before build: %w", err)
			}
			response.Body.Close()
			if response.StatusCode != 200 {
				return nil, fmt.Errorf("release local inference memory: HTTP %d", response.StatusCode)
			}
		}
		cmd := exec.CommandContext(buildContext, "wendy", "--json", "run", "--prefix", directory, "--detach", "--wait-ready", "--yes", "--build-type", "docker")
		cmd.WaitDelay = 2 * time.Second
		output := &tailWriter{}
		cmd.Stdout, cmd.Stderr = output, output
		h.event("build", "Building and starting "+id+" on this device.", "app_deploy")
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("app build/deployment failed: %w: %s", err, strings.TrimSpace(string(output.data)))
		}
	}
	// TCP readiness alone can match another listener. Verify the exact program.
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", port)
	req, _ := http.NewRequestWithContext(ctx, "GET", endpoint+"/app.html", nil)
	response, err := h.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	source, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(source)
	if response.StatusCode != 200 || hex.EncodeToString(digest[:]) != metadata["sha256"] {
		return nil, errors.New("deployed app did not serve the expected program")
	}
	metadata["container_deployed"], metadata["status"], metadata["url"] = true, "running_verified", endpoint
	raw, err = json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(directory, "app.json"), raw, 0600); err != nil {
		return nil, err
	}
	h.event("build", "App is running and served the verified source.", "app_deploy")
	return metadata, nil
}
func (h *house) apps() []map[string]any {
	result := []map[string]any{}
	files, _ := filepath.Glob(filepath.Join(h.cfg.directory, "apps", "*", "app.json"))
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var value map[string]any
		if json.Unmarshal(raw, &value) == nil {
			if _, ok := value["created_at"]; !ok {
				if info, err := os.Stat(file); err == nil {
					value["created_at"] = info.ModTime().UTC().Format(time.RFC3339Nano)
				}
			}
			result = append(result, value)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		a, _ := result[i]["created_at"].(string)
		b, _ := result[j]["created_at"].(string)
		return a < b
	})
	return result
}
