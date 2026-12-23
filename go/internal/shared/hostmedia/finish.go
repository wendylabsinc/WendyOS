package hostmedia

// Completion keeps provisioning and release failures distinct. Once the
// image is written, a failure here must never trigger a second flash.
type Completion struct {
	Target                   Drive
	Attached                 bool
	ProvisionErr, ReleaseErr error
}

// Finish provisions a written drive and releases it even after a failed
// configuration attempt. Provision may discover the drive at a new path.
// Once detached, the original path may already belong to another disk.
func Finish(target Drive, provision func(Drive) (Drive, bool, error), release func(Drive) error) Completion {
	result := Completion{Target: target, Attached: true}
	if provision != nil {
		result.Target, result.Attached, result.ProvisionErr = provision(target)
	}
	if result.Attached && release != nil {
		result.ReleaseErr = release(result.Target)
	}
	return result
}
