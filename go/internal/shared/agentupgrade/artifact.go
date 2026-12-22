package agentupgrade

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

func checkELFArchitecture(data []byte, deviceArch string) error {
	// Only amd64 and arm64 are supported targets.
	switch deviceArch {
	case "amd64", "arm64":
		// supported, continue
	default:
		return fmt.Errorf("device reports unsupported architecture %q; only amd64 and arm64 are supported", deviceArch)
	}

	// ELF magic + header fields up to e_machine occupy 20 bytes.
	if len(data) < 20 {
		return nil
	}
	if data[0] != 0x7f || data[1] != 'E' || data[2] != 'L' || data[3] != 'F' {
		return nil // not an ELF binary — skip check
	}

	// Respect EI_DATA (byte 5) when reading the 2-byte e_machine field at offset 18.
	const (
		elfDataLittle = 1 // ELFDATA2LSB
		elfDataBig    = 2 // ELFDATA2MSB

		emX86_64  = 62  // EM_X86_64  → amd64
		emAArch64 = 183 // EM_AARCH64 → arm64
	)

	var machine uint16
	switch data[5] {
	case elfDataLittle:
		machine = uint16(data[18]) | uint16(data[19])<<8
	case elfDataBig:
		machine = uint16(data[18])<<8 | uint16(data[19])
	default:
		return nil // unknown ELF endianness — skip check
	}

	var binaryArch string
	switch machine {
	case emX86_64:
		binaryArch = "amd64"
	case emAArch64:
		binaryArch = "arm64"
	default:
		return nil // unrecognised ELF machine type — let the device decide
	}

	if binaryArch != deviceArch {
		return fmt.Errorf("binary is %s but device is %s; provide the correct binary for this device", binaryArch, deviceArch)
	}
	return nil
}

// isZipArchive reports whether data begins with the zip local-file-header
// magic "PK\x03\x04" (what ditto -c -k produces).
func isZipArchive(data []byte) bool {
	return len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 0x03 && data[3] == 0x04
}

// DarwinExecutableSHA256 extracts and hashes the executable the Mac agent
// will launch from the uploaded app-bundle ZIP. The relaunched agent reports
// the hash of its mapped executable, making even same-version dev updates
// distinguishable from the process that performed the on-disk replacement.
func DarwinExecutableSHA256(data []byte) (string, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("opening ZIP: %w", err)
	}

	var executable *zip.File
	for _, file := range archive.File {
		name := path.Clean(strings.TrimPrefix(file.Name, "./"))
		parts := strings.Split(name, "/")
		if len(parts) != 4 || !strings.HasSuffix(parts[0], ".app") ||
			parts[1] != "Contents" || parts[2] != "MacOS" || parts[3] != "WendyAgentMac" {
			continue
		}
		if executable != nil {
			return "", errors.New("ZIP contains more than one WendyAgentMac executable")
		}
		executable = file
	}
	if executable == nil {
		return "", errors.New("ZIP does not contain a top-level WendyAgentMac.app executable")
	}

	reader, err := executable.Open()
	if err != nil {
		return "", fmt.Errorf("opening WendyAgentMac executable: %w", err)
	}
	defer reader.Close()

	h := sha256.New()
	if _, err := io.Copy(h, reader); err != nil {
		return "", fmt.Errorf("hashing WendyAgentMac executable: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// isELFBinary reports whether data begins with the ELF magic (0x7f 'E' 'L'
// 'F'). This only sniffs the container format, not architecture — amd64 and
// arm64 ELF binaries both match. Architecture is validated separately by
// checkELFArchitecture.
func isELFBinary(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x7f && data[1] == 'E' && data[2] == 'L' && data[3] == 'F'
}

// isMachOBinary reports the thin and universal Mach-O magic values. A local
// macOS CLI executable is not a Linux agent binary; accepting it as a generic
// non-ELF payload would install bytes that systemd cannot execute and strand
// the device's agent.
func isMachOBinary(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch string(data[:4]) {
	case "\xfe\xed\xfa\xce", "\xce\xfa\xed\xfe", // 32-bit thin, big/little endian
		"\xfe\xed\xfa\xcf", "\xcf\xfa\xed\xfe", // 64-bit thin, big/little endian
		"\xca\xfe\xba\xbe", "\xbe\xba\xfe\xca", // 32-bit universal, big/little endian
		"\xca\xfe\xba\xbf", "\xbf\xba\xfe\xca": // 64-bit universal, big/little endian
		return true
	default:
		return false
	}
}

// CheckLocalArtifact validates a payload against the device OS,
// so a mismatched artifact (a Linux ELF pushed to a Mac, or a macOS zip pushed
// to a Linux box) is caught locally instead of failing deep inside the agent's
// UpdateAgent stream. On darwin only the container format is checked — the
// Swift agent itself verifies the zip's contents (sha256, codesign) once it
// lands. On every other OS, architecture validation is delegated unchanged to
// checkELFArchitecture, which stays lenient toward non-ELF payloads (shell
// wrapper scripts, etc.).
func CheckLocalArtifact(data []byte, deviceOS, deviceArch string) error {
	if strings.EqualFold(deviceOS, "darwin") {
		if isZipArchive(data) {
			return nil
		}
		if isELFBinary(data) {
			return fmt.Errorf("this device runs macOS; the artifact must be the wendy-agent-macos-%s-<version>.zip app bundle "+
				"(build one with swift/Scripts/Build.sh), not a Linux agent binary", deviceArch)
		}
		return errors.New("this device runs macOS; the artifact must be a wendy-agent-macos zip app bundle")
	}
	if isMachOBinary(data) {
		osLabel := deviceOS
		if osLabel == "" {
			osLabel = "Linux"
		}
		return fmt.Errorf("the artifact is a macOS Mach-O executable, but this device runs %s; provide the Wendy agent Linux ELF binary", osLabel)
	}

	if isZipArchive(data) {
		osLabel := deviceOS
		if osLabel == "" {
			osLabel = "linux"
		}
		return fmt.Errorf("the artifact looks like a macOS agent zip, but this device runs %s; provide the wendy-agent Linux binary", osLabel)
	}
	return checkELFArchitecture(data, deviceArch)
}
