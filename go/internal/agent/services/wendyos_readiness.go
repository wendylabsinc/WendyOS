package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const wendyOSReadinessLimit = 64 * 1024

// updaterRootfsRefusal asks the exact selected engine whether its rootfs
// strategy is ready. Current Orin engines use boot-chain A/B, which does not
// require the legacy RootfsRedundancyLevel setting. Call only for the typed,
// validated volatile-zero incompatibility; all other preparation runs normally.
// It returns "" when the engine is ready. Older engines and unavailable or
// ambiguous verdicts retain the legacy refusal, and the returned reason says
// which of those it was so the caller can report more than "reflash".
func updaterRootfsRefusal(ctx context.Context, binary string) string {
	raw, _, runErr := runReadinessCheck(ctx, binary)
	refusal := rootfsReadinessRefusal(raw)
	// `check` exits 5 with a well-formed verdict naming the failing checks;
	// any other failed run has nothing more specific to report than its error.
	if runErr != nil && (refusal == "" || refusal == malformedReadiness) {
		return "no verdict: " + runErr.Error()
	}
	return refusal
}

func runReadinessCheck(ctx context.Context, binary string) ([]byte, string, error) {
	probe, cancel := context.WithTimeout(ctx, wendyOSDetectTimeout)
	defer cancel()
	cmd := exec.CommandContext(probe, binary, "check", "--json")
	cmd.Env = envWithPath("/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	// Bound both captured output and a descendant retaining the stdout pipe.
	cmd.WaitDelay = 250 * time.Millisecond
	output := &readinessOutput{}
	stderr := &readinessOutput{}
	cmd.Stderr = stderr
	cmd.Stdout = output
	runErr := cmd.Run()
	if probe.Err() != nil {
		return nil, "", probe.Err()
	}
	return output.buffer.Bytes(), stderr.buffer.String(), runErr
}

// Capability discovery is independent of readiness. A pending update, for
// example, exits 5 but still reports the protocol for the rollback retry.
func updaterSupportsDriverGate(ctx context.Context) (bool, error) {
	binary, found := resolveWendyOSBinary()
	if !found {
		return false, errors.New("wendyos-update binary not found")
	}
	raw, stderr, err := runReadinessCheck(ctx, binary)
	var exit *exec.ExitError
	if err != nil {
		if !errors.As(err, &exit) {
			return false, err
		}
		// Engines predating check print usage for an unknown verb.
		if exit.ExitCode() == 1 && len(raw) == 0 && strings.Contains(stderr, "usage:\n  wendyos-update install <url|path>") && !strings.Contains(stderr, "wendyos-update check") && !strings.Contains(stderr, "--driver-gate") {
			return false, nil
		}
		if exit.ExitCode() != 5 {
			return false, err
		}
	}
	return driverGateCapability(raw, err == nil)
}

func driverGateCapability(raw []byte, ready bool) (bool, error) {
	result := readinessObject(raw)
	invalid := errors.New("invalid wendyos-update check response")
	if string(result["ok"]) != strconv.FormatBool(ready) {
		return false, invalid
	}
	failed, _, valid := readinessChecks(result)
	if !valid || (len(failed) == 0) != ready {
		return false, invalid
	}
	field, ok := result["capabilities"]
	if !ok {
		return false, nil
	}
	var caps map[string]json.RawMessage
	if json.Unmarshal(field, &caps) != nil || caps == nil {
		return false, invalid
	}
	switch string(caps["driver_gate"]) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	default:
		return false, invalid
	}
}

type readinessOutput struct{ buffer bytes.Buffer }

func (b *readinessOutput) Write(p []byte) (int, error) {
	if len(p) > wendyOSReadinessLimit-b.buffer.Len() {
		return 0, errors.New("updater readiness output exceeds limit")
	}
	return b.buffer.Write(p)
}

const (
	rootfsReadinessCheck = "rootfs A/B redundancy"
	malformedReadiness   = "malformed verdict"
	// Check names come from the updater's output and end up in a user-facing
	// error; keep what is echoed short.
	readinessReasonLimit = 256
)

func readinessChecks(result map[string]json.RawMessage) (failed []string, foundRootfs bool, valid bool) {
	var checks []map[string]json.RawMessage
	if json.Unmarshal(result["checks"], &checks) != nil || len(checks) == 0 {
		return nil, false, false
	}
	found := false
	names := map[string]bool{}
	for _, check := range checks {
		var name string
		if json.Unmarshal(check["name"], &name) != nil || name == "" || names[name] {
			return nil, false, false
		}
		names[name] = true
		switch string(check["ok"]) {
		case "true":
		case "false":
			failed = append(failed, strconv.Quote(name))
		default:
			return nil, false, false
		}
		if name == rootfsReadinessCheck {
			found = true
		}
	}
	return failed, found, true
}

// rootfsReadinessRefusal returns "" only for a verdict in which every check,
// including the rootfs one, passed; otherwise why the verdict does not delegate.
func rootfsReadinessRefusal(raw []byte) string {
	result := readinessObject(raw)
	failed, found, valid := readinessChecks(result)
	if !valid {
		return malformedReadiness
	}
	if len(failed) > 0 {
		reason := "failed checks: " + strings.Join(failed, ", ")
		if len(reason) > readinessReasonLimit {
			reason = reason[:readinessReasonLimit] + "…"
		}
		return reason
	}
	if string(result["ok"]) != "true" {
		return malformedReadiness
	}
	if !found {
		return "verdict did not report " + strconv.Quote(rootfsReadinessCheck)
	}
	return ""
}

// Accept additive fields while refusing duplicate keys at every object level.
func readinessJSONValue(d *json.Decoder, depth int) bool {
	if depth > 32 {
		return false
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		return true
	}
	switch delimiter {
	case '{':
		keys := map[string]bool{}
		for d.More() {
			token, err := d.Token()
			key, ok := token.(string)
			if err != nil || !ok || keys[key] {
				return false
			}
			keys[key] = true
			if !readinessJSONValue(d, depth+1) {
				return false
			}
		}
		token, err = d.Token()
		return err == nil && token == json.Delim('}')
	case '[':
		for d.More() {
			if !readinessJSONValue(d, depth+1) {
				return false
			}
		}
		token, err = d.Token()
		return err == nil && token == json.Delim(']')
	default:
		return false
	}
}

func readinessObject(raw []byte) map[string]json.RawMessage {
	if len(raw) > wendyOSReadinessLimit {
		return nil
	}
	// encoding/json otherwise accepts duplicate keys with last-value-wins.
	d := json.NewDecoder(bytes.NewReader(raw))
	if !readinessJSONValue(d, 0) {
		return nil
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	return result
}
