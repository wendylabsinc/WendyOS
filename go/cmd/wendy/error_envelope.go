package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
)

// errorEnvelope is the single line JSON mode writes to stderr for a failed
// command. Its shape is a published contract (see "Errors in JSON mode" in
// docs/clients/wendy-cli/global-flags.md): add fields, never rename or
// remove them.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code      string   `json:"code"`
	Exit      int      `json:"exit"`
	Message   string   `json:"message"`
	Retryable bool     `json:"retryable"`
	NextSteps []string `json:"next_steps"`
	// CorrelationID is the correlation id of the failed service call, for
	// support.
	CorrelationID  string            `json:"correlation_id,omitempty"`
	CarrierReasons map[string]string `json:"carrier_reasons,omitempty"`
}

// reportFailure reports err the way the invocation asked for (a JSON envelope
// or styled text, both on stderr) and returns the process exit status.
// User cancellations print nothing. Tour and desktop installer children exit
// 130 so their parent can distinguish declining an install from completing it.
func reportFailure(stderr io.Writer, err error, executed *cobra.Command, args []string) int {
	if errors.Is(err, commands.ErrUserCancelled) {
		if os.Getenv("WENDY_TELEMETRY_ENTRYPOINT") == "tour" || os.Getenv("WENDY_DESKTOP_INSTALLER") == "1" {
			return 130
		}
		return 0
	}
	if err == nil {
		return 0
	}
	var reported *commands.ReportedExitError
	if errors.As(err, &reported) {
		return reported.ExitCode()
	}
	class := errorClass(err)
	outcome := outcomeForClass(class)
	// A panic's stack is what a bug report needs. JSON mode prints it before
	// the envelope, which stays the last line; text mode after the message.
	var internal *internalError
	isInternal := errors.As(err, &internal)
	if commands.JSONErrorsRequested(executed, args) {
		if isInternal {
			fmt.Fprintf(stderr, "%s\n", bytes.TrimRight(internal.stack, "\n"))
		}
		if writeErrorEnvelope(stderr, newErrorEnvelope(err, class, outcome, executed)) == nil {
			return outcome.exit
		}
		// Encoding strings cannot realistically fail; if it does, fall
		// through so the failure is still reported, as text.
	}
	text := renderError(err)
	if id := cloudrequest.ErrorCorrelationID(err); id != "" {
		text += "\n  (correlation id: " + id + ")"
	}
	fmt.Fprintln(stderr, text)
	if isInternal {
		fmt.Fprintf(stderr, "\n%s", internal.stack)
	}
	return outcome.exit
}

func newErrorEnvelope(err error, class string, outcome errorOutcome, executed *cobra.Command) errorEnvelope {
	code := class
	if code == "" || code == "other" {
		code = "error"
	}
	message, steps := plainErrorReport(err)
	if class == "cli_usage" && len(steps) == 0 && executed != nil {
		steps = append(steps, fmt.Sprintf("Run '%s --help' for usage.", executed.CommandPath()))
	}
	_, _, reasons := sessionbroker.OperatorCarrierChecks(err)
	return errorEnvelope{Error: errorBody{
		CarrierReasons: reasons,
		Code:           code,
		Exit:           outcome.exit,
		Message:        message,
		Retryable:      outcome.retryable,
		NextSteps:      steps,
		CorrelationID:  cloudrequest.ErrorCorrelationID(err),
	}}
}

// plainErrorReport returns err as the unstyled text renderError would show,
// minus the recovery steps, which it returns separately: the steps
// formatError adds and those attached anywhere in err's chain.
func plainErrorReport(err error) (string, []string) {
	var text string
	var steps []string
	var diagnostic interface {
		error
		CLIMessage() string
	}
	if errors.As(err, &diagnostic) {
		// CLIMessage is a styled rendering of the text Error() already holds.
		text = err.Error()
	} else {
		f := formatErrorParts(err)
		text, steps = f.text, f.steps
	}
	steps = append(steps, commands.NextSteps(err)...)
	text = commands.StripNextSteps(text, err)
	for _, step := range steps {
		text = withoutStep(text, step)
	}
	return strings.TrimSpace(ansi.Strip(text)), cleanSteps(steps)
}

// withoutStep removes the first occurrence of step from text, together with
// what separates it from the text before it: the standard indented line
// ("\n  step"), a plain line ("\nstep"), or a sentence in the same line
// (" step"), tried in that order.
func withoutStep(text, step string) string {
	for _, sep := range []string{"\n  ", "\n", " "} {
		if strings.Contains(text, sep+step) {
			return strings.Replace(text, sep+step, "", 1)
		}
	}
	return text
}

// cleanSteps strips styling, drops blank and repeated steps, and never
// returns nil, so next_steps always encodes as a JSON array.
func cleanSteps(steps []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, step := range steps {
		step = strings.TrimSpace(ansi.Strip(step))
		if step == "" || seen[step] {
			continue
		}
		seen[step] = true
		out = append(out, step)
	}
	return out
}

// writeErrorEnvelope writes env as one line. HTML escaping is off so advice
// such as "ssh wendy@<host>" keeps its angle brackets as written.
func writeErrorEnvelope(w io.Writer, env errorEnvelope) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}
