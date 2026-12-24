package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/cli/pluginmode"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
)

func (s *mcpServer) registerStatusTools(srv *server.MCPServer) {
	desc := "Return current MCP session connection state, cached CLI update details, and a plain-English suggested next step. Call this first to orient yourself. cli_update.available means a newer release is known; false does not confirm a successful release check."
	if s.relay {
		desc = "Return the current connection state and a plain-English suggested next step. Call this first to orient yourself."
	}
	statusOpts := []mcpgo.ToolOption{mcpgo.WithDescription(desc)}
	statusOpts = append(statusOpts, readOnly()...)
	statusOpts = append(statusOpts, localOnly()...)
	srv.AddTool(mcpgo.NewTool("wendy_status", statusOpts...), s.handleWendyStatus)
}

func (s *mcpServer) handleWendyStatus(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn, connType, target := s.connectionSnapshot()
	auth := s.authState(time.Now())
	loginErr := auth.loginErr

	if conn == nil {
		next := "Call device_list, then device_connect with the returned device selector. For uninstalled hardware enable setup with wendy_tools, then use os_install_plan. An empty scan does not establish a network failure."
		if s.hostSimulators() {
			next = "Call device_list, then device_connect with the returned device selector. " +
				"If no physical device is available and the task needs no physical hardware, use a local simulator rather than skipping on-device checks: " +
				"device_connect boots a listed vm:NAME without asking; ask the user before simulator_create (simulator group) downloads a new one. " +
				"For uninstalled hardware enable setup with wendy_tools, then use os_install_plan. An empty scan does not establish a network failure."
		}
		if s.relay {
			next = "Call device_list, then device_connect with the returned device selector. For uninstalled hardware use os_install_plan. An empty scan does not establish a network failure."
		}
		// Signing in only reaches Cloud devices: gating discovery on it made
		// agents wait for a sign-in that local targets never needed.
		if auth.state == "logged_out" || auth.state == "expired" {
			signedOut := auth.signedOutReason()
			local := "LAN devices that are not Cloud-enrolled need no sign-in."
			if s.hostSimulators() {
				local = "Local simulators and " + local
			}
			next += " " + signedOut + ", so device_list omits Cloud devices. " + local +
				" Call auth_login and show the user the link only when the task needs a Cloud device or a device error asks for a sign-in."
		} else if loginErr != nil {
			next += " " + failedLoginNotice
		}
		out := map[string]any{
			"connected":             false,
			"suggested_next_step":   next,
			"auth":                  auth.state,
			"tool_groups":           s.selectedToolGroups(),
			"cli_version":           version.Version,
			"cli_update":            s.cliUpdateStatus(),
			"installation_planning": s.installation.Plan != nil,
			"installation_jobs":     s.installation.Start != nil,
			"simulator_management":  s.simulators.List != nil,
			"proxy_diagnostics":     s.proxyDiagnostics(),
		}
		addPluginStatus(out)
		if loginErr != nil {
			out["auth_login_error"] = loginErr.Error()
		}
		return s.statusResult(out), nil
	}

	host := conn.Host
	if host == "" {
		host = "device"
	}
	next := fmt.Sprintf("Connected to %s via %s. Use run or inspect containers and logs; enable specialist groups with wendy_tools.", host, connType)
	if s.relay {
		next = fmt.Sprintf("Connected to %s via %s. Use run or inspect containers and logs.", host, connType)
	}
	// A retained connection object is not a working connection, and a Cloud
	// connection outlives the session that opened it: run starts a new CLI
	// process that must open its own. Recommend a deployment for neither.
	lost := connectionLost(conn)
	switch {
	case lost:
		next = fmt.Sprintf("The connection to %s was lost and reconnecting is failing. Call device_connect with the same device selector before using run or the device tools.", host)
	case connType == "cloud" && (auth.state == "logged_out" || auth.state == "expired"):
		next = fmt.Sprintf("Connected to %s via cloud, but %s, so run and new Cloud connections will fail. Call auth_login and show the user the link before deploying.", host, lowerFirst(auth.signedOutReason()))
	case connType == "cloud" && loginErr != nil:
		next = fmt.Sprintf("Connected to %s via cloud. %s", host, failedLoginNotice)
	}
	out := map[string]any{
		"connected":             !lost,
		"tool_groups":           s.selectedToolGroups(),
		"cli_version":           version.Version,
		"cli_update":            s.cliUpdateStatus(),
		"installation_planning": s.installation.Plan != nil,
		"installation_jobs":     s.installation.Start != nil,
		"simulator_management":  s.simulators.List != nil,
		"device":                host,
		"connection_type":       connType,
		"suggested_next_step":   next,
		"proxy_diagnostics":     s.proxyDiagnostics(),
	}
	out["auth"] = auth.state
	if loginErr != nil {
		out["auth_login_error"] = loginErr.Error()
	}
	if target.Device != "" {
		out["command_target"] = target
	}
	addPluginStatus(out)
	return s.statusResult(out), nil
}

// failedLoginNotice follows a status whose saved session is unexpired but
// whose latest auth_login did not finish.
const failedLoginNotice = "The last auth_login did not finish (see auth_login_error), so Wendy Cloud may still ask for a sign-in; call auth_login again if a Cloud tool or run does."

// signedOutReason says why no saved session can reach Wendy Cloud.
func (a authStatus) signedOutReason() string {
	switch {
	case a.refused:
		return "Wendy Cloud refused the saved session"
	case a.state == "expired":
		return "The Wendy Cloud session has expired"
	}
	return "Not signed in to Wendy Cloud"
}

// lowerFirst lowers s's first letter for use inside a sentence.
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// statusResult drops what a hosted chat has no use for: CLI upgrade details,
// the local command target, group state, app-proxy diagnostics and plugin
// setup hints.
func (s *mcpServer) statusResult(out map[string]any) *mcpgo.CallToolResult {
	s.mu.RLock()
	v1 := s.toolProfile == "workflow-v1"
	s.mu.RUnlock()
	if v1 && !s.relay {
		if out["connected"] == true {
			out["suggested_next_step"] = "Use the saved workflow with job_submit; batch dependent calls in the client. Keep terminal waits and read-only recovery outside repeated model decisions."
		} else if _, lost := out["device"]; !lost {
			out["suggested_next_step"] = "Wendy MCP V1 requires an explicitly configured startup target (--device). Use the standard profile for discovery/sign-in, then restart with the selected target. No target or execution permission is inferred."
		}
	}
	if s.relay {
		for _, k := range []string{"cli_update", "command_target", "tool_groups", "proxy_diagnostics", "plugin"} {
			delete(out, k)
		}
	}
	return okResult(out)
}

// addPluginStatus adds a "plugin" block to a wendy_status result when the
// Wendy plugin started this server: the client it runs in and, when that
// client also has a user-level wendy server, the file configuring it and how
// to remove it. In Claude the duplicate lists every Wendy tool twice; in Codex
// the user-level entry shadows the plugin's same-name server. Because of that
// shadowing, a Codex session whose entry existed at startup runs the
// user-level server, not this one, so the Codex hint shows only when the
// entry was added after the session started.
func addPluginStatus(out map[string]any) {
	client := pluginmode.Client()
	if client == "" {
		return
	}
	plugin := map[string]any{"client": client}
	if home, err := os.UserHomeDir(); err == nil {
		if path, found := pluginmode.UserLevelServer(client, home); found {
			plugin["duplicate_server"] = path
			switch {
			case client == "codex":
				plugin["fix"] = fmt.Sprintf("%s defines a user-level wendy MCP server. In Codex it takes the place of the plugin's server of the same name when a session starts, so new Codex sessions run that entry rather than the plugin's. `wendy mcp setup` keeps it because the Codex IDE extension, which loads no plugins, uses it. To run the plugin's copy instead, remove it with `codex mcp remove wendy` and start a new Codex session.", path)
			case pluginmode.SetupRemovesUserLevelServer(client, home):
				plugin["fix"] = fmt.Sprintf("%s also configures a user-level wendy MCP server, so every Wendy tool is listed twice. Run '%s mcp setup' (it removes that entry because the plugin provides the server), then restart this client.", path, pluginmode.CLIInvocation())
			default:
				plugin["fix"] = fmt.Sprintf("%s also configures a user-level wendy MCP server, so every Wendy tool is listed twice. `wendy mcp setup` keeps that entry (it was customized, or the plugin is not installed for your user and enabled). If you use Wendy only through the plugin, remove it with `claude mcp remove wendy -s user`, then restart this client.", path)
			}
		}
	}
	out["plugin"] = plugin
}
