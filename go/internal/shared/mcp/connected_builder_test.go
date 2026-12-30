//go:build !windows

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestConnectedBuilderLifetime(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	for _, mode := range []string{"success", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := New(&config.Config{}, nil)
			conn := &grpcclient.AgentConnection{Host: "example", Addr: "example:50052"}
			s.SetConn(conn)
			pidFile := filepath.Join(t.TempDir(), "pid")
			s.SetProjectBackend(ProjectBackend{Run: func(ctx context.Context, got *grpcclient.AgentConnection, r deploy.Request) (*deploy.Receipt, error) {
				script := `sleep 60 & echo $! > "$1"; echo built;`
				if mode != "success" {
					script += " wait"
				}
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script, "builder", pidFile)
				cmd.Stdout, cmd.Stderr = r.Progress, r.Progress
				err := buildprocess.Run(ctx, cmd)
				return &deploy.Receipt{Status: "started"}, err
			}})
			args := map[string]any{"project_path": runProject(t), "wait_ready": false, "include_output": true}
			if mode == "timeout" {
				args["timeout_seconds"] = 1
			}
			type response struct {
				result *mcpgo.CallToolResult
				err    error
			}
			done := make(chan response, 1)
			go func() {
				result, err := s.handleRun(ctx, callToolReq("run", args))
				done <- response{result, err}
			}()
			deadline := time.Now().Add(5 * time.Second)
			var pid int
			for pid == 0 && time.Now().Before(deadline) {
				data, _ := os.ReadFile(pidFile)
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				if pid == 0 {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if pid <= 0 {
				t.Fatal("builder did not start")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case reply := <-done:
				result, err := reply.result, reply.err
				if err != nil {
					t.Fatal(err)
				}
				out := structuredMap(t, result)
				if mode == "success" && (result.IsError || out["output"] != "built") || mode == "cancel" && out["error_code"] != string(errCodeCancelled) || mode == "timeout" && out["error_code"] != string(errCodeTimeout) {
					t.Fatalf("%+v", out)
				}
			case <-time.After(6 * time.Second):
				t.Fatal("builder did not return")
			}
			deadline = time.Now().Add(2 * time.Second)
			for {
				stat, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
				if err != nil || strings.HasPrefix(strings.TrimSpace(string(stat)), "Z") {
					break
				}
				if time.Now().After(deadline) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatal("builder left a running child")
				}
				time.Sleep(10 * time.Millisecond)
			}
			s.SetProjectBackend(ProjectBackend{Run: func(_ context.Context, got *grpcclient.AgentConnection, _ deploy.Request) (*deploy.Receipt, error) {
				if got != conn {
					t.Fatal("session lost")
				}
				return &deploy.Receipt{Status: "started"}, nil
			}})
			result, err := s.handleRun(t.Context(), callToolReq("run", args))
			if err != nil || result.IsError {
				t.Fatal("session unusable")
			}
		})
	}
}
