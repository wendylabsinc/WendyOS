//go:build darwin || linux || windows

package commands

import (
	"bytes"
	"context"
	"debug/elf"
	"fmt"
	"os"

	"github.com/diskfs/go-diskfs/partition/gpt"
)

// localInstallAgent retains the validated bytes so a long download or a retry
// cannot replace them with a different build from the same path.
type localInstallAgent struct {
	path string
	data []byte
	arch string
}

// agentSeed is the agent os install leaves on /config for the first boot: a
// local --binary, or the latest release for the image's channel and CPU, so a
// nightly image is not handed an older stable agent.
type agentSeed struct {
	local     *localInstallAgent
	nightly   bool
	arch      string
	ownerKeys []byte // preEnrollOptions.ownerKeys
}

// seedArtifactFn is a variable so tests can stub the download.
var seedArtifactFn = resolveAgentArtifact

// seedAgent downloads the release seed; without a known CPU it is arm64, as before.
func seedAgent(seed agentSeed) (binary []byte, version string, err error) {
	arch := seed.arch
	if arch == "" {
		arch = "arm64"
	}
	// os install passes no context this far, so Ctrl+C cannot stop this download.
	binary, version, _, err = seedArtifactFn(context.Background(), "linux", arch, seed.nightly)
	return binary, version, err
}

func readInstallAgent(path string) (*localInstallAgent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading --binary: %w", err)
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("--binary must be a Linux ELF executable: %w", err)
	}
	defer f.Close()
	if f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX {
		return nil, fmt.Errorf("--binary must target Linux, but its ELF OS ABI is %s", f.OSABI)
	}
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB ||
		(f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
		return nil, fmt.Errorf("--binary must be a 64-bit little-endian Linux ELF executable")
	}
	var arch string
	switch f.Machine {
	case elf.EM_AARCH64:
		arch = "arm64"
	case elf.EM_X86_64:
		arch = "amd64"
	default:
		return nil, fmt.Errorf("--binary has unsupported ELF architecture %s; expected arm64 or x86_64", f.Machine)
	}
	return &localInstallAgent{path: path, data: data, arch: arch}, nil
}

func (a *localInstallAgent) checkArchitecture(arch string) error {
	if a == nil {
		return nil
	}
	if arch == "" {
		return fmt.Errorf("cannot determine image architecture for --binary; use a supported --device-type or an image with an architecture-specific GPT root partition")
	}
	if a.arch != arch {
		return fmt.Errorf("--binary is %s but the image is %s; provide a matching Linux ELF wendy-agent binary", a.arch, arch)
	}
	return nil
}

func installDeviceArchitecture(device string) string {
	switch device {
	case "raspberry-pi-3", "raspberry-pi-4", "raspberry-pi-5", "orange-pi-5-pro",
		"jetson-agx-orin", "jetson-orin-nano", "jetson-agx-thor", go2DeviceType, g1PC2DeviceType, "vm-arm64":
		return "arm64"
	case "x86_64", "vm-x86-64":
		return "amd64"
	}
	if _, ok := dragonwingBoardFor(device); ok {
		return "arm64"
	}
	return ""
}

// Prefer the image's root partition type over the device catalog. Local images
// have no catalog entry, so an unknown or ambiguous architecture is an error.
func installImageArchitecture(layout *imageGPT, device string) (string, error) {
	arch := ""
	if layout != nil {
		for _, p := range layout.table.Partitions {
			var next string
			switch p.Type {
			case gpt.LinuxRootArm64:
				next = "arm64"
			case gpt.LinuxRootX86_64:
				next = "amd64"
			case gpt.LinuxRootArm, gpt.LinuxRootX86, gpt.LinuxRootIA64:
				return "", fmt.Errorf("--binary does not support image root partition architecture %s", p.Type)
			default:
				continue
			}
			if arch != "" && arch != next {
				return "", fmt.Errorf("--binary cannot be used with an image containing multiple root architectures")
			}
			arch = next
		}
	}
	if arch == "" {
		arch = installDeviceArchitecture(device)
	}
	return arch, nil
}

func (a *localInstallAgent) checkImage(layout *imageGPT, device string) error {
	if a == nil {
		return nil
	}
	arch, err := installImageArchitecture(layout, device)
	if err != nil {
		return err
	}
	return a.checkArchitecture(arch)
}
