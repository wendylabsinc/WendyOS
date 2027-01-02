package mcp

import (
	"encoding/json"
	"errors"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// runTargetErrResult maps a runTarget failure to an error code. With no
// connection and no explicit selector there is nothing to deploy to: report
// NOT_CONNECTED, the code every device tool uses, rather than blaming the
// arguments. Everything else is a genuine argument problem.
func (s *mcpServer) runTargetErrResult(req mcpgo.CallToolRequest, err error) *mcpgo.CallToolResult {
	conn, _, _ := s.connectionSnapshot()
	if conn == nil && !runHasExplicitTarget(req) {
		return errResult(errCodeNotConnected, "no device connected and no device given: call device_list, then device_connect with a returned device selector, or pass it as device (host:port, vm:NAME or a cloud:// selector)")
	}
	return errResult(errCodeInvalidArgument, err.Error())
}

func runHasExplicitTarget(req mcpgo.CallToolRequest) bool {
	for _, key := range []string{"device", "device_name", "cloud_grpc", "broker_url"} {
		if stringParam(req, key) != "" {
			return true
		}
	}
	return false
}

// runDiagnosticWindow bounds how much of the output tail is searched. The CLI
// prints its final error last, so only the end can hold it; searching the
// whole tail would let a build log that merely mentions a phrase decide the code.
const runDiagnosticWindow = 1024

// runRefusals are the failures the CLI reports before it sends anything to
// the device, by the error class and a phrase of the message in its JSON
// error, with what the tool says instead of its generic failure text: unlike
// other failures, there is no device state to inspect afterwards.
var runRefusals = []struct{ code, phrase, message, nextStep string }{
	{
		// checkRunBuildPrerequisites in package commands reports a full disk
		// and a missing Buildx plugin together; the class stays disk_full.
		// Ahead of the disk entry, which the same output also matches.
		code:     "disk_full",
		phrase:   "Docker Buildx is not installed",
		message:  "Nothing was deployed: there is too little free disk space for this run, and Docker has no Buildx plugin to build the image. The output names the disk, ways to free space and how to install Buildx.",
		nextStep: "Show the user the ways to free disk space in the output and ask before deleting anything. Ask them to install the Docker Buildx plugin, then run again.",
	},
	{
		// buildxNotInstalledError in package commands.
		code:     "builder_unavailable",
		phrase:   "Docker Buildx is not installed",
		message:  "Nothing was deployed: Docker on this computer has no Buildx plugin, which Wendy needs to build the image.",
		nextStep: "Ask the user to install the Docker Buildx plugin (https://docs.docker.com/go/buildx/), check it with `docker buildx version`, then run again.",
	},
	{
		// checkLocalBuildSpace, checkDeviceDiskSpace and deviceImageSpaceError
		// in package commands.
		code:     "disk_full",
		phrase:   "not enough free disk space",
		message:  "Nothing was deployed: there is too little free disk space for this run, on this computer or on the device. The output names the disk and ways to free space.",
		nextStep: "Show the user the ways to free disk space in the output and ask before deleting anything, then run again.",
	},
	{
		// checkAgentEntitlements in package commands. Other mismatches share
		// the class, so the phrase picks this one out.
		code:     "project_target_mismatch",
		phrase:   "the device's agent does not support",
		message:  "Nothing was deployed: the device does not support an entitlement in wendy.json. The output names the entitlement and why.",
		nextStep: "Show the user the next steps in the output (usually wendy device update, or removing the entitlement from wendy.json) and ask before changing anything, then run again.",
	},
}

// runRefusal returns what the tool reports when a failed `wendy run` child
// stopped at one of runRefusals, and ok=false for any other failure. Only the
// CLI's own error decides: a build log or receipt that mentions a phrase must
// not report a run that deployed as one that deployed nothing. Without a JSON
// error the tool falls back to its generic text, which says to inspect the
// device.
func runRefusal(output string) (message, nextStep string, ok bool) {
	code, text, found := runErrorEnvelope(output)
	if !found {
		return "", "", false
	}
	return refusalForClass(code, text)
}

// In-process progress may include arbitrary compiler output. Only the
// adapter's typed error can establish a refusal or authentication failure.
func connectedFailure(err error) (errorCode, string, string, bool) {
	var classified interface{ RunErrorClass() string }
	class := ""
	if errors.As(err, &classified) {
		class = classified.RunErrorClass()
	}
	switch {
	case class == "auth_session_ambiguous" || errors.Is(err, config.ErrMultipleSessions):
		return errCodeMultipleSessions, "", "", false
	case class == "auth_required" || class == "auth_login_expired" || class == "device_auth_required" || errors.Is(err, config.ErrNotLoggedIn):
		return errCodeAuthRequired, "", "", false
	}
	if err == nil {
		return errCodeInternal, "", "", false
	}
	message, next, ok := refusalForClass(class, err.Error())
	return errCodeInternal, message, next, ok
}

func refusalForClass(code, text string) (string, string, bool) {
	for _, r := range runRefusals {
		if code == r.code && strings.Contains(text, r.phrase) {
			return r.message, r.nextStep, true
		}
	}
	return "", "", false
}

// runErrorEnvelope returns the class and message of the error a `wendy run
// --json` child reports, the {"error":{...}} line that ends its stderr
// (errorEnvelope in cmd/wendy). A receipt on stdout comes through another
// pipe and can arrive after it, so the last two lines are read.
func runErrorEnvelope(output string) (code, message string, ok bool) {
	rest := output
	for range 2 {
		rest = strings.TrimRight(rest, " \t\r\n")
		if rest == "" {
			break
		}
		line := rest
		if i := strings.LastIndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[i+1:], rest[:i]
		} else {
			rest = ""
		}
		var envelope struct {
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(line), &envelope) == nil && envelope.Error != nil && envelope.Error.Code != "" {
			return envelope.Error.Code, envelope.Error.Message, true
		}
	}
	return "", "", false
}

// runFailureCode classifies a failed `wendy run` child from its final
// diagnostic. The CLI reports errors as text on stderr, so match the stable
// messages it prints for credential problems; anything else stays INTERNAL.
func runFailureCode(output string) errorCode {
	if len(output) > runDiagnosticWindow {
		output = output[len(output)-runDiagnosticWindow:]
	}
	switch {
	case strings.Contains(output, config.ErrMultipleSessions.Error()):
		return errCodeMultipleSessions
	case strings.Contains(output, "wendy auth login"), strings.Contains(output, "no login for cloud"):
		// "not logged in; run 'wendy auth login' ...", the provisioned agent's
		// "Unauthorized. Run 'wendy auth login' ...", and a cloud selector whose
		// org/tenant has no stored login.
		return errCodeAuthRequired
	default:
		return errCodeInternal
	}
}
