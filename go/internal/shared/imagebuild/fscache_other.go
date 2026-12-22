//go:build !darwin && !linux

package imagebuild

// DigestCacheFSEligible reports false: this platform has no file identity
// (fileidentity_other.go), so it has no digest cache either.
func DigestCacheFSEligible(string) bool { return false }
