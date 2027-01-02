package commands

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func writeWendyJSON(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wendy.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write wendy.json: %v", err)
	}
	return dir
}

func TestCameraCredentialsFromConfig(t *testing.T) {
	dir := writeWendyJSON(t, `{
		"appId": "demo",
		"version": "0.1.0",
		"entitlements": [
			{ "type": "camera", "user": "admin", "password": "hunter2" }
		]
	}`)
	user, password, found := cameraCredentialsFromConfig(dir)
	if !found {
		t.Fatal("credentials in wendy.json were not found")
	}
	if user != "admin" || password != "hunter2" {
		t.Fatalf("got %q/%q, want admin/hunter2", user, password)
	}
}

// A camera entitlement with no credentials is the common case and must not be
// mistaken for a configured login.
func TestCameraCredentialsFromConfigAbsent(t *testing.T) {
	cases := map[string]string{
		"no credentials on entitlement": `{
			"appId": "demo", "version": "0.1.0",
			"entitlements": [{ "type": "camera" }]
		}`,
		"no camera entitlement": `{
			"appId": "demo", "version": "0.1.0",
			"entitlements": [{ "type": "gpu" }]
		}`,
		"no entitlements": `{ "appId": "demo", "version": "0.1.0" }`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, found := cameraCredentialsFromConfig(writeWendyJSON(t, body)); found {
				t.Fatalf("%s was treated as configured credentials", name)
			}
		})
	}

	// A directory with no wendy.json at all is not an error either.
	if _, _, found := cameraCredentialsFromConfig(t.TempDir()); found {
		t.Fatal("a directory with no wendy.json reported credentials")
	}
}

// wendy.json wins, and no prompt happens even when one would be possible.
func TestResolveCameraCredentialsPrefersConfig(t *testing.T) {
	dir := writeWendyJSON(t, `{
		"appId": "demo", "version": "0.1.0",
		"entitlements": [{ "type": "camera", "user": "operator", "password": "fromconfig" }]
	}`)
	client := &cameraPairTestClient{}
	err := resolveCameraCredentials(t.Context(), newDiscardOutputCmd(), client, 200, dir, true)
	got := client.saved
	if err != nil {
		t.Fatalf("resolveCameraCredentials: %v", err)
	}
	if got == nil {
		t.Fatal("credentials were never stored")
	}
	if got.GetUsername() != "operator" || got.GetPassword() != "fromconfig" {
		t.Fatal("stored credentials did not match wendy.json")
	}
	if got.GetDeviceId() != 200 {
		t.Fatalf("device id = %d, want 200", got.GetDeviceId())
	}
}

// With no wendy.json, the environment stands in for a prompt so unattended runs
// still work.
func TestResolveCameraCredentialsFromEnvironment(t *testing.T) {
	t.Setenv("WENDY_CAMERA_PASSWORD", "fromenv")
	client := &cameraPairTestClient{}
	err := resolveCameraCredentials(t.Context(), newDiscardOutputCmd(), client, 201, t.TempDir(), true)
	got := client.saved
	if err != nil {
		t.Fatalf("resolveCameraCredentials: %v", err)
	}
	if got.GetPassword() != "fromenv" {
		t.Fatal("stored password did not match the environment")
	}
	if got.GetUsername() != defaultCameraUser {
		t.Fatalf("username = %q, want %q", got.GetUsername(), defaultCameraUser)
	}
}

// Nothing to read and nowhere to prompt must produce an actionable error rather
// than hang waiting on a terminal that is not there.
func TestResolveCameraCredentialsNonInteractive(t *testing.T) {
	client := &cameraPairTestClient{}
	err := resolveCameraCredentials(t.Context(), newDiscardOutputCmd(), client, 202, t.TempDir(), false)
	if client.saved != nil {
		t.Fatal("credentials were stored despite having none")
	}
	if !errors.Is(err, errNoCameraCredentials) {
		t.Fatalf("err = %v, want errNoCameraCredentials", err)
	}
	for _, want := range []string{"wendy.json", "WENDY_CAMERA_PASSWORD", "camera login 202"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// Even a partially echoed or transformed value must stay out of the error
// chain. Camera playback may obtain these credentials without a terminal.
func TestResolveCameraCredentialsStoreFailure(t *testing.T) {
	t.Setenv("WENDY_CAMERA_PASSWORD", "test-password")
	config := writeWendyJSON(t, `{
		"appId": "demo", "version": "0.1.0",
		"entitlements": [{ "type": "camera", "user": "admin", "password": "test-password" }]
	}`)
	for _, dir := range []string{config, t.TempDir()} {
		remote := status.Error(codes.Internal, "admin:test%2Dpassword")
		client := &cameraPairTestClient{err: remote}
		err := resolveCameraCredentials(t.Context(), newDiscardOutputCmd(), client, 200, dir, true)
		if client.saved == nil || err == nil || err.Error() != "saving camera login failed" || errors.Is(err, remote) || errors.Unwrap(err) != nil {
			t.Fatal("camera playback must surface only the safe pairing failure")
		}
	}
}

// An environment password means no terminal is needed.
func TestCameraPromptAllowedWithEnvironment(t *testing.T) {
	t.Setenv("WENDY_CAMERA_PASSWORD", "x")
	if !cameraPromptAllowed(false) {
		t.Fatal("an environment password should count as promptable")
	}
	if !cameraPromptAllowed(true) {
		t.Fatal("non-interactive playback should still accept an environment password")
	}
}

func TestCameraPromptDisabledNonInteractively(t *testing.T) {
	t.Setenv("WENDY_CAMERA_PASSWORD", "")
	if cameraPromptAllowed(true) {
		t.Fatal("non-interactive playback must not prompt for a password")
	}
}

// newDiscardOutputCmd returns a command whose output goes nowhere, so prompts in
// tests do not write to the test log.
func newDiscardOutputCmd() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd
}
