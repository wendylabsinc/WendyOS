package commands

import (
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestShellQuoteArg(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"wendyos-ccr1.local", "wendyos-ccr1.local"}, // ordinary name left bare
		{"", "''"},
		{"has space", "'has space'"},
		{"foo;rm -rf ~", "'foo;rm -rf ~'"},
		{"$(reboot)", "'$(reboot)'"},
		{"a'b", `'a'\''b'`}, // embedded single quote
	} {
		if got := agentdial.ShellQuoteArg(tc.in); got != tc.want {
			t.Errorf("shellQuoteArg(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A pin keyed by an mDNS display alias can carry arbitrary bytes. The recovery
// command must not paste into a shell as anything but a single, inert argument.
func TestDevicePinRefusalQuotesUntrustedAlias(t *testing.T) {
	const alias = "evil; rm -rf ~ #"
	msg := agentdial.PinDiagnostic{Hostname: alias, Heading: "blocked", Details: "x"}.Message(nil)
	if want := "wendy device unpin '" + alias + "'\n"; !strings.Contains(msg, want) {
		t.Errorf("recovery command not shell-quoted, want %q in:\n%s", want, msg)
	}
	if strings.Contains(msg, "unpin evil;") {
		t.Errorf("unquoted injection reached the recovery command:\n%s", msg)
	}
}

func TestDevicePinRefusalRecoveryPresentation(t *testing.T) {
	type observedDeviceIdentity = agentdial.ObservedIdentity
	const changedIdentityStep = agentdial.ChangedIdentityStep
	errDeviceIdentityRefused := agentdial.ErrDeviceIdentityRefused
	blocksUnauthenticatedFallback := agentdial.BlocksUnauthenticatedFallback

	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })
	readPins := writePinTestConfig(t, map[string]config.DevicePin{
		"wendyos-ccr1": {OrgID: 2, CloudGRPC: "cloud.example:443", AssetID: "481"},
	})
	var err error
	out := captureStderr(t, func() {
		err = enforceDeviceIdentity("wendyos-ccr1.local", observedDeviceIdentity{})
	})
	if out != "" {
		t.Fatalf("refusal printed before the CLI rendered it: %q", out)
	}
	if !errors.Is(err, errDeviceIdentityRefused) || !blocksUnauthenticatedFallback(err) {
		t.Fatalf("refusal must still block unauthenticated fallback: %v", err)
	}
	if pin := readPins()["wendyos-ccr1"]; pin.OrgID != 2 || pin.AssetID != "481" {
		t.Fatalf("refusal changed the saved pin: %+v", pin)
	}
	msg := err.Error()
	// A saved device answering unenrolled is confirmed SSH style; without a
	// terminal the refusal explains it and names the one next step.
	for _, want := range []string{
		`device "wendyos-ccr1.local" now answers as a device that is not enrolled`,
		"reinstalled or reset", "something else may be answering", changedIdentityStep,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "\x1b") {
		t.Fatalf("programmatic error contains terminal styling: %q", msg)
	}
	var diagnostic interface {
		PinMessage(*agentdial.PinStyle) string
	}
	if !errors.As(err, &diagnostic) {
		t.Fatalf("refusal has no CLI presentation: %v", err)
	}
	rendered := diagnostic.PinMessage(pinStyle)
	if got := ansi.Strip(rendered); got != "✗ "+msg {
		t.Errorf("CLI and programmatic recovery guidance differ:\n%s\n%s", got, msg)
	}
	if strings.Count(rendered, "✗") != 1 {
		t.Errorf("want one error heading:\n%s", rendered)
	}
	lines := strings.Split(rendered, "\n")
	if !strings.Contains(lines[0], "\x1b[") {
		t.Error("test precondition: heading must be colored")
	}
	for _, line := range lines[1:] {
		plain := ansi.Strip(line)
		if strings.HasPrefix(plain, "Saved:") || strings.HasPrefix(plain, "Now:") {
			continue
		}
		if strings.Contains(line, "\x1b[") {
			t.Errorf("recovery prose should be plain: %q", line)
		}
	}
	t.Log("\n" + rendered)
}
