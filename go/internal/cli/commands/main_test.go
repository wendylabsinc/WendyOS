package commands

import (
	"context"
	"crypto"
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// TestMain sandboxes HOME/USERPROFILE to a throwaway directory for the whole
// package. Several commands (notably `wendy tour`) derive real filesystem paths
// from the user's home directory; without this guard a test that drives those
// code paths would scaffold into the developer's real ~/Documents or mutate
// ~/.wendy. Individual tests may still override HOME via t.Setenv. It also
// clears WENDY_DEVICE, which the root command would otherwise apply.
//
// It also lets postStart openURL hooks reach browserOpen, which tests swap for
// a recorder: `go test` has no interactive terminal, so the production gate
// (defaultPostStartBrowserAllowed, tested directly) would otherwise suppress
// every hook those tests observe. It sets WENDY_CLOUD_INSECURE for the fake
// plaintext clouds (see below).
func TestMain(m *testing.M) {
	// UI initialization starts LAN discovery immediately, even if its returned
	// tea.Cmd is never run. Default to a closed, empty stream so UI tests cannot
	// leave live probes racing with another test's global stubs (or use the
	// developer's LAN). Stream-specific tests install their own event fixtures;
	// the discovery package tests the real engine with controlled backends.
	lanStreamFn = func(context.Context, discovery.StreamOptions) <-chan discovery.LANEvent {
		events := make(chan discovery.LANEvent)
		close(events)
		return events
	}

	postStartBrowserAllowed = func() bool { return true }
	// A test that reaches the Linux QEMU or the EIM install offer without its
	// own stub fails here instead of running sudo or Homebrew on the host.
	installLinuxPackagesFn = func(context.Context, []string) error { return errors.New("test ran a Linux package manager") }
	installEIMFn = func(context.Context) error { return errors.New("test ran Homebrew to install EIM") }
	// Connection helpers also launch an eager provisioning browse outside
	// the model stream. Use an empty default fixture so that browse cannot
	// outlive a test and probe real devices through another test's dial seam.
	// Tests for provisioning advertisements replace it with explicit rows.
	discoverLANDevices = func(context.Context, time.Duration) ([]models.LANDevice, error) {
		return nil, nil
	}
	// A named device that does not answer is then looked for on USB. Default
	// to no USB interfaces, so a failed dial in a test neither lists this
	// machine's interfaces nor dials a board plugged into it. Tests of the USB
	// paths install their own candidates.
	usbDirectCandidatesFn = func() []discovery.USBDirectCandidate { return nil }
	// Ladder tests dial fake and unroutable endpoints; the local-key rung
	// would dial each of them again. Tests of that rung install a key.
	cliDial.LocalOperatorKey = func() (crypto.Signer, error) { return nil, fs.ErrNotExist }
	// Every os install with --device-type reads install aliases first. Tests
	// that exercise an alias install a manifest; the rest must not reach GCS.
	fetchInstallMainManifest = func(context.Context, int) (*mainManifest, error) {
		return &mainManifest{}, nil
	}
	// The OS-update driver pre-flight reads the target release the same way.
	targetReleaseFn = func(context.Context, string, string, int) (deviceVersion, error) {
		return deviceVersion{}, errors.New("test read the target release without a stub")
	}
	// A developer who exported WENDY_DEVICE (as the docs suggest) must not
	// have it copied into deviceFlag by every test that executes the root
	// command, and leak from there into later tests.
	os.Unsetenv("WENDY_DEVICE")
	// A shell inside a plugin-launched Claude/Codex session exports
	// WENDY_PLUGIN, which switches the CLI into plugin-managed behavior.
	os.Unsetenv("WENDY_PLUGIN")
	// The fake clouds these tests start are plaintext gRPC servers, so the
	// package opts in to plaintext the same way a developer would against a
	// local dev cloud. The TLS default itself is pinned in clouddefaults.
	os.Setenv(clouddefaults.CloudInsecureEnv, "true")
	if tmp, err := os.MkdirTemp("", "wendy-commands-test-home-"); err == nil {
		os.Setenv("HOME", tmp)
		os.Setenv("USERPROFILE", tmp) // Windows: os.UserHomeDir consults this
		code := m.Run()
		os.RemoveAll(tmp)
		os.Exit(code)
	}
	os.Exit(m.Run())
}
