package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// steppedError stands in for commands' next-steps error: steps appended to
// the message in the usual layout, and exposed through NextSteps.
type steppedError struct {
	cause error
	steps []string
}

func (e steppedError) Error() string {
	return e.cause.Error() + "\n  " + strings.Join(e.steps, "\n  ")
}
func (e steppedError) Unwrap() error       { return e.cause }
func (e steppedError) NextSteps() []string { return e.steps }

// decodeEnvelope asserts out is exactly one line of JSON and decodes it.
func decodeEnvelope(t *testing.T, out string) errorBody {
	t.Helper()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("stderr is not exactly one line: %q", out)
	}
	var env errorEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("stderr is not JSON: %v\n%s", err, out)
	}
	return env.Error
}

func TestReportFailure_UserCancellationIsSilentSuccess(t *testing.T) {
	t.Setenv("WENDY_TELEMETRY_ENTRYPOINT", "")
	for _, err := range []error{nil, commands.ErrUserCancelled} {
		var out strings.Builder
		if code := reportFailure(&out, err, nil, []string{"--json"}); code != 0 || out.Len() != 0 {
			t.Errorf("reportFailure(%v) = %d, %q; want 0 and no output", err, code, out.String())
		}
	}
}

func TestReportedExitIsSilentAndTrackedAsFailure(t *testing.T) {
	clearCIEnv(t)
	events := captureAnalytics(t)
	root := &cobra.Command{Use: "wendy"}
	project := &cobra.Command{Use: "project"}
	command := &cobra.Command{Use: "optimize"}
	root.AddCommand(project)
	project.AddCommand(command)
	err := fmt.Errorf("optimization report: %w", &commands.ReportedExitError{})

	trackCommand(command, err, time.Millisecond)
	if len(*events) != 1 || (*events)[0].event != "command_executed" ||
		(*events)[0].props["command_name"] != "wendy project optimize" ||
		(*events)[0].props["success"] != "false" || (*events)[0].props["error_class"] != "other" {
		t.Fatalf("reported failure telemetry = %+v", *events)
	}
	for _, args := range [][]string{{"--json"}, {"--json=false"}} {
		var stderr strings.Builder
		if code := reportFailure(&stderr, err, command, args); code != 1 || stderr.Len() != 0 {
			t.Errorf("reportFailure(%q) = %d, %q; want 1 and no stderr", args, code, stderr.String())
		}
	}
}

func TestReportFailure_JSONEnvelope(t *testing.T) {
	var out strings.Builder
	err := fmt.Errorf("listing cloud devices: %w", config.ErrNotLoggedIn)
	code := reportFailure(&out, err, nil, []string{"--json", "cloud", "discover"})
	if code != 3 {
		t.Errorf("exit = %d, want 3", code)
	}
	got := decodeEnvelope(t, out.String())
	want := errorBody{
		Code:      "auth_required",
		Exit:      3,
		Message:   "listing cloud devices: not logged in; run 'wendy auth login' first",
		NextSteps: []string{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("envelope = %+v, want %+v", got, want)
	}
	if !strings.Contains(out.String(), `"next_steps":[]`) {
		t.Errorf("next_steps must encode as an array even when empty: %s", out.String())
	}
}

// Text mode must print exactly what main printed before JSON mode existed.
// The goldens use the ASCII color profile and include the current clock
// recovery advice; only the exit status differs from text mode on main.
func TestReportFailure_TextModeIsUnchanged(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	for _, tc := range []struct {
		err    error
		exit   int
		golden string
	}{
		{fmt.Errorf("listing cloud devices: %w", config.ErrNotLoggedIn), 3,
			"✗ listing cloud devices: not logged in; run 'wendy auth login' first\n"},
		{fmt.Errorf("querying device version: %w", status.Error(codes.Unavailable,
			`connection error: desc = "transport: authentication handshake failed: remote error: tls: bad certificate"`)), 1,
			"✗ querying device version: TLS handshake rejected by device (possible clock skew or cert mismatch).\n" +
				"  If the device clock may be wrong, run 'wendy device sync-time' on the same LAN, then retry.      \n" +
				"  For full TLS details rerun with WENDY_TLS_DEBUG=1                                                \n"},
		{errors.Join(errors.New("api: build failed\nstep 3/7 exited 1"), errors.New("worker: build failed")), 1,
			"✗ api: build failed \nstep 3/7 exited 1   \nworker: build failed\n"},
		{fmt.Errorf("connecting: %w", diagnosticTestError{}), 1,
			"connecting: ✗ Connection blocked\n\n  wendy device unpin device.local\n"},
	} {
		var out strings.Builder
		if code := reportFailure(&out, tc.err, nil, []string{"--json=false"}); code != tc.exit {
			t.Errorf("reportFailure(%v) exit = %d, want %d", tc.err, code, tc.exit)
		}
		if out.String() != tc.golden {
			t.Errorf("text output = %q, want main's %q", out.String(), tc.golden)
		}
	}
}

func TestReportFailure_UsageErrorsExitTwoAndPointAtHelp(t *testing.T) {
	root := &cobra.Command{Use: "wendy"}
	info := &cobra.Command{Use: "info", Run: func(*cobra.Command, []string) {}}
	root.AddCommand(info)

	var out strings.Builder
	err := errors.New(`unknown command "banana" for "wendy"`)
	if code := reportFailure(&out, err, root, []string{"--json", "banana"}); code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	got := decodeEnvelope(t, out.String())
	if got.Code != "cli_usage" || got.Retryable || !reflect.DeepEqual(got.NextSteps, []string{"Run 'wendy --help' for usage."}) {
		t.Errorf("envelope = %+v", got)
	}
}

func TestReportFailure_StepsLeaveTheMessage(t *testing.T) {
	var out strings.Builder
	err := steppedError{
		cause: fmt.Errorf("device %q could not be reached: %w", "127.0.0.1:1", dialedError{"127.0.0.1:1", refusedDial}),
		steps: []string{"Check that it is powered on."},
	}
	reportFailure(&out, err, nil, []string{"--json"})
	got := decodeEnvelope(t, out.String())
	wantMessage := `device "127.0.0.1:1" could not be reached: Could not connect to device at 127.0.0.1:1. Is it powered on and connected to the network?`
	if got.Message != wantMessage {
		t.Errorf("message = %q, want %q", got.Message, wantMessage)
	}
	if !reflect.DeepEqual(got.NextSteps, []string{"Check that it is powered on."}) {
		t.Errorf("next_steps = %q", got.NextSteps)
	}
}

// Review focus: advice text keeps its angle brackets, and a styled
// diagnostic is reported without its ✗ marker or colour.
func TestReportFailure_EnvelopeTextIsPlain(t *testing.T) {
	var out strings.Builder
	tlsErr := steppedError{
		cause: fmt.Errorf("querying device version: %w", status.Error(codes.Unavailable,
			`connection error: desc = "transport: authentication handshake failed: remote error: tls: bad certificate"`)),
		steps: []string{"Retry with --device <host>."},
	}
	reportFailure(&out, tlsErr, nil, []string{"--json"})
	if !strings.Contains(out.String(), "Retry with --device <host>.") || strings.Contains(out.String(), "u003c") {
		t.Errorf("advice was HTML-escaped or lost: %s", out.String())
	}
	got := decodeEnvelope(t, out.String())
	if got.Message != "querying device version: TLS handshake rejected by device (possible clock skew or cert mismatch)." || len(got.NextSteps) != 3 {
		t.Errorf("envelope = %+v", got)
	}

	out.Reset()
	reportFailure(&out, fmt.Errorf("connecting: %w", diagnosticTestError{}), nil, []string{"--json"})
	got = decodeEnvelope(t, out.String())
	if got.Message != "connecting: plain programmatic error" || strings.ContainsAny(got.Message, "✗\x1b") {
		t.Errorf("diagnostic message = %q, want the plain Error() text", got.Message)
	}
}

// Review focus: multi-line and joined errors still produce exactly one line.
func TestReportFailure_MultiLineErrorsStayOneLine(t *testing.T) {
	var out strings.Builder
	err := errors.Join(errors.New("api: build failed\nstep 3/7 exited 1"), errors.New("worker: build failed"))
	reportFailure(&out, err, nil, []string{"--json"})
	got := decodeEnvelope(t, out.String())
	if got.Message != "api: build failed\nstep 3/7 exited 1\nworker: build failed" || got.Code != "error" || got.Exit != 1 {
		t.Errorf("envelope = %+v", got)
	}
}

// inlineAdviceError stands in for errors whose advice is part of the
// message rather than an indented line, such as the provisioned-agent
// "Unauthorized. Run 'wendy auth login' ..." error.
type inlineAdviceError struct{ steps []string }

func (e inlineAdviceError) Error() string {
	return "Unauthorized. " + e.steps[0] + "\nLast mTLS error: tls: expired certificate\n" + e.steps[1]
}
func (e inlineAdviceError) NextSteps() []string { return e.steps }

// Advice that sits in the message must reach next_steps, and leave the
// message, whatever its layout.
func TestReportFailure_AdviceInTheMessageBecomesNextSteps(t *testing.T) {
	var out strings.Builder
	reportFailure(&out, commands.UnknownSubcommandError([]string{"device", "inf"}), nil, []string{"--json", "device", "inf"})
	got := decodeEnvelope(t, out.String())
	if got.Message != `unknown command "inf" for "wendy device"` ||
		!reflect.DeepEqual(got.NextSteps, []string{"Did you mean 'wendy device info'?", "Run 'wendy device --help' to see the available commands."}) {
		t.Errorf("unknown subcommand envelope = %+v", got)
	}

	out.Reset()
	login := "Run 'wendy auth login' with an account that can access this provisioned wendy-agent."
	refresh := "Your stored certificates may be outdated. Run 'wendy auth refresh-certs' to re-issue them."
	reportFailure(&out, fmt.Errorf("connecting: %w", inlineAdviceError{[]string{login, refresh}}), nil, []string{"--json"})
	got = decodeEnvelope(t, out.String())
	if got.Message != "connecting: Unauthorized.\nLast mTLS error: tls: expired certificate" ||
		!reflect.DeepEqual(got.NextSteps, []string{login, refresh}) {
		t.Errorf("unauthorized envelope = %+v", got)
	}
}

// A failed call ends with its correlation id, after the message and its
// steps; JSON mode carries it as correlation_id. Without one nothing changes.
func TestReportFailure_CorrelationID(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	cause := status.Error(codes.PermissionDenied, "not a member of this organization")
	failed := fmt.Errorf("listing devices: %w", &cloudrequest.CorrelatedError{Err: cause, ID: "3f1c2a9e-7b4d-4c1e-9a5f-0d2b8e6c4a71"})

	var text strings.Builder
	reportFailure(&text, failed, nil, []string{"--json=false"})
	if !strings.HasSuffix(text.String(), "\n  (correlation id: 3f1c2a9e-7b4d-4c1e-9a5f-0d2b8e6c4a71)\n") {
		t.Errorf("text output does not end with the correlation id: %q", text.String())
	}

	var plain strings.Builder
	reportFailure(&plain, fmt.Errorf("listing devices: %w", cause), nil, []string{"--json=false"})
	if want := strings.TrimSuffix(text.String(), "  (correlation id: 3f1c2a9e-7b4d-4c1e-9a5f-0d2b8e6c4a71)\n"); plain.String() != want {
		t.Errorf("without a correlation id: %q, want %q", plain.String(), want)
	}

	var js strings.Builder
	reportFailure(&js, failed, nil, []string{"--json"})
	if got := decodeEnvelope(t, js.String()); got.CorrelationID != "3f1c2a9e-7b4d-4c1e-9a5f-0d2b8e6c4a71" || strings.Contains(got.Message, "correlation id") {
		t.Errorf("envelope = %+v, want correlation_id set and the message unchanged", got)
	}
	js.Reset()
	reportFailure(&js, fmt.Errorf("listing devices: %w", cause), nil, []string{"--json"})
	if strings.Contains(js.String(), "correlation_id") {
		t.Errorf("envelope without a correlation id names one: %s", js.String())
	}
}

// An error shows only the id of the call it came from: a refused HTTP call
// earlier in the command does not lend its id to a later, unrelated failure.
func TestReportFailure_NoBorrowedCorrelationID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, nil)
	resp, err := cloudrequest.HTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	refused := cloudrequest.Correlate(resp, errors.New("token endpoint returned 401"))

	var text strings.Builder
	reportFailure(&text, refused, nil, []string{"--json=false"})
	if !strings.Contains(text.String(), "(correlation id: "+cloudrequest.ErrorCorrelationID(refused)+")") {
		t.Errorf("the refused call's own error lacks its id: %q", text.String())
	}
	text.Reset()
	reportFailure(&text, errors.New("could not open project file"), nil, []string{"--json=false"})
	if strings.Contains(text.String(), "correlation id") {
		t.Errorf("an unrelated failure shows a correlation id: %q", text.String())
	}
}

// In a joined HTTP + gRPC failure (auth refresh --all), an HTTP call's
// correlation id must not make the HTTP error pass for the gRPC one: the gRPC
// rewrite and the error class both belong to the gRPC error.
func TestJoinedHTTPAndGRPCFailure_GRPCErrorKeepsItsRole(t *testing.T) {
	httpErr := &cloudrequest.CorrelatedError{Err: errors.New("token endpoint returned 500"), ID: "3f1c2a9e-7b4d-4c1e-9a5f-0d2b8e6c4a71"}
	err := errors.Join(httpErr, status.Error(codes.Unavailable, "transport closing"))
	if got := formatErrorParts(err).text; !strings.HasPrefix(got, "token endpoint returned 500\n") {
		t.Fatalf("formatted = %q, want the HTTP text kept and only the gRPC text rewritten", got)
	}
	if got := errorClass(err); got != "grpc_unavailable" {
		t.Fatalf("errorClass = %q, want grpc_unavailable", got)
	}
}

func TestCameraReasonInJSONEnvelope(t *testing.T) {
	for _, reason := range []string{streamreason.CameraInUse, streamreason.IPCameraNoCredentials, "arbitrary agent text"} {
		var out strings.Builder
		err := streamreason.New(codes.FailedPrecondition, "busy", reason, nil)
		reportFailure(&out, err, nil, []string{"--json"})
		body := decodeEnvelope(t, out.String())
		if reason == streamreason.CameraInUse || reason == streamreason.IPCameraNoCredentials {
			if body.CameraReason != reason {
				t.Fatal(out.String())
			}
		} else if strings.Contains(out.String(), "camera_reason") {
			t.Fatal(out.String())
		}
	}
}
