package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Both commands must stage the target kernel's rebuild before the OS update,
// so the add-on loads on the first boot of the new slot.
func TestUpdateStagesDriverAddonsBeforeTheOSUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, []string{"--pr", "4470"}},
		{"device update", newDeviceUpdateCmd, []string{"--pr", "4470", "--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servePRManifest(t, 4470, "")
			stubDriverExtensionsFor(t, []extensionEntry{
				{Name: "acme-nic", KernelVersion: "6.19.0", Path: "pr/4470/acme-nic.raw"},
			}, nil)
			var installs []*fakeInstallStream
			device := &prImageDevice{image: "pr-4470", drivers: connWith(fakeDriverClient{installs: &installs}, "acme-nic").DriverService}
			stagedBeforeUpdate := -1
			device.onUpdate = func() { stagedBeforeUpdate = len(installs) }

			out, err := runPRUpdate(t, device, tc.newCmd, tc.args...)
			if err != nil || !device.updated {
				t.Fatalf("error = %v, updated = %v, want the update to succeed\n%s", err, device.updated, out)
			}
			if device.allowLoss {
				t.Fatal("normal update bypassed driver check")
			}
			if stagedBeforeUpdate != 1 {
				t.Errorf("%d rebuilds staged when the OS update started, want 1", stagedBeforeUpdate)
			}
			if len(installs) != 1 || len(installs[0].specs) != 1 {
				t.Fatalf("installs = %d, want the rebuild staged once\n%s", len(installs), out)
			}
			if spec := installs[0].specs[0]; !spec.GetStageOnly() || spec.GetKernelVersion() != "6.19.0" {
				t.Errorf("staged %+v, want stage-only for kernel 6.19.0", spec)
			}
		})
	}
}

// With no rebuild to stage and nobody to ask, the OS step stops and names the
// way to go ahead; --no-drivers goes ahead.
func TestDeviceUpdateStopsBeforeLosingAnAddon(t *testing.T) {
	servePRManifest(t, 4471, "")
	stubDriverExtensionsFor(t, nil, nil) // the release publishes no add-ons
	device := &prImageDevice{image: "pr-4471", drivers: connWithAddons("acme-nic").DriverService}

	out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--pr", "4471", "--yes")
	if err == nil || device.updated || !strings.Contains(err.Error(), "acme-nic") || !strings.Contains(err.Error(), "--no-drivers") {
		t.Fatalf("error = %v, updated = %v, want the OS step stopped naming acme-nic and --no-drivers\n%s", err, device.updated, out)
	}

	out, err = runPRUpdate(t, device, newDeviceUpdateCmd, "--pr", "4471", "--yes", "--no-drivers")
	if err != nil || !device.updated || !device.allowLoss {
		t.Fatalf("error = %v, updated = %v, want --no-drivers to update anyway\n%s", err, device.updated, out)
	}
}

// A published artifact names its release, so --artifact-url stages exactly as
// --pr does instead of refusing for want of a target kernel.
func TestUpdateWithAPublishedArtifactURLStagesDriverAddons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, nil},
		{"device update", newDeviceUpdateCmd, []string{"--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servePRManifest(t, 4472, "")
			stubDriverExtensionsFor(t, []extensionEntry{
				{Name: "acme-nic", KernelVersion: "6.19.0", Path: "pr/4472/acme-nic.raw"},
			}, nil)
			var installs []*fakeInstallStream
			device := &prImageDevice{image: "pr-4472", drivers: connWith(fakeDriverClient{installs: &installs}, "acme-nic").DriverService}

			args := append([]string{"--artifact-url", gcsBaseURL + "/pr/4472/update.wendy"}, tc.args...)
			out, err := runPRUpdate(t, device, tc.newCmd, args...)
			if err != nil || !device.updated {
				t.Fatalf("error = %v, updated = %v, want the update to succeed\n%s", err, device.updated, out)
			}
			if len(installs) != 1 || installs[0].specs[0].GetKernelVersion() != "6.19.0" {
				t.Fatalf("installs = %d, want the 6.19.0 rebuild staged\n%s", len(installs), out)
			}
		})
	}
}

// --yes means no prompts: a run that would lose an add-on stops and names
// --no-drivers even in a terminal.
func TestDeviceUpdateYesNeverAsksAboutDriverAddons(t *testing.T) {
	servePRManifest(t, 4473, "")
	stubDriverExtensionsFor(t, nil, nil)
	prev := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return true }
	t.Cleanup(func() { isInteractiveTerminalFn = prev })
	device := &prImageDevice{image: "pr-4473", drivers: connWithAddons("acme-nic").DriverService}

	out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--pr", "4473", "--yes")
	if err == nil || device.updated || !strings.Contains(err.Error(), "--no-drivers") {
		t.Fatalf("error = %v, updated = %v, want a refusal naming --no-drivers without a prompt\n%s", err, device.updated, out)
	}
}

// A generation-pinned link to a published artifact names the same release.
func TestArtifactReleaseIgnoresTheQuery(t *testing.T) {
	servePRManifest(t, 4474, "")
	version, pr, err := artifactRelease(t.Context(), "raspberry-pi-5", gcsBaseURL+"/pr/4474/update.wendy?generation=3")
	if err != nil || version != "pr-4474" || pr != 4474 {
		t.Fatalf("got %q, %d, %v; want pr-4474, 4474", version, pr, err)
	}
}

// The release is looked up under the device type of the agent just installed:
// an older agent may report a type the manifest does not know.
func TestDeviceUpdateArtifactURLUsesTheUpdatedAgentsDeviceType(t *testing.T) {
	servePRManifest(t, 4475, "")
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "pr/4475/acme-nic.raw"},
	}, nil)
	var installs []*fakeInstallStream
	device := &prImageDevice{image: "pr-4475", staleDeviceType: "raspberry-pi-5-devkit-wendyos",
		drivers: connWith(fakeDriverClient{installs: &installs}, "acme-nic").DriverService}
	binary := filepath.Join(t.TempDir(), "wendy-agent")
	if err := os.WriteFile(binary, []byte("dev agent"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--binary", binary, "--artifact-url", gcsBaseURL+"/pr/4475/update.wendy", "--yes")
	if err != nil || !device.updated || len(installs) != 1 {
		t.Fatalf("error = %v, updated = %v, installs = %d; want the rebuild staged under the new agent's device type\n%s", err, device.updated, len(installs), out)
	}
}
