package osimage

import (
	"fmt"
	"strings"
)

// EDLBundle pins the archive used for a Qualcomm emergency download installation.
type EDLBundle struct {
	URL       string
	Checksum  string
	SizeBytes int64
	Version   string
}

// ResolveEDLBundle requires a complete dedicated artifact when present.
// Older releases can publish the same archive as the generic image.
func ResolveEDLBundle(dm *Manifest, board, version string) (*EDLBundle, error) {
	v, ok := dm.Versions[version]
	if !ok {
		return nil, fmt.Errorf("version %s not found for %s", version, board)
	}
	path, sum, size := v.QcomflashPath, v.QcomflashChecksum, v.QcomflashSizeBytes
	var missing []string
	if path == "" {
		missing = append(missing, "qcomflash_path")
	}
	if sum == "" {
		missing = append(missing, "qcomflash_checksum")
	}
	if size <= 0 {
		missing = append(missing, "qcomflash_size_bytes")
	}
	switch len(missing) {
	case 0:
	case 3:
		// No dedicated triple at all: an IQ-8275 bundle is also published
		// under the generic image fields.
		path, sum, size = v.Path, v.Checksum, v.SizeBytes
	default:
		// Falling back from a half-published triple would fetch a different
		// artifact, and a size of zero skips the disk-space pre-flight the
		// ~23x extraction depends on.
		return nil, fmt.Errorf("version %s publishes an incomplete flash bundle: %s missing from the manifest",
			version, strings.Join(missing, ", "))
	}
	// The generic fallback is held to the dedicated triple's bar: a size of zero
	// skips the disk-space pre-flight, and the extraction then dies with ENOSPC
	// part way through instead of refusing before the download.
	var unusable []string
	if path == "" {
		unusable = append(unusable, "path")
	}
	if size <= 0 {
		unusable = append(unusable, "size_bytes")
	}
	if len(unusable) > 0 {
		return nil, fmt.Errorf("version %s has no usable flash bundle in the manifest: %s missing",
			version, strings.Join(unusable, ", "))
	}
	return &EDLBundle{
		URL:       BaseURL + "/" + path,
		Checksum:  sum,
		SizeBytes: size,
		Version:   version,
	}, nil
}
