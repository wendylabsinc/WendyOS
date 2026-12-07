// Package releaseregistry maps OS artifact URLs onto the release registry, so
// the agent and the CLI recognise the same artifacts.
package releaseregistry

import (
	"net/url"
	"strings"
)

// ArtifactPath is rawURL's path inside the registry at origin (a bucket URL such
// as https://storage.googleapis.com/<bucket>), or "" when rawURL is not in it.
// The scheme and query are ignored, so a signed or generation-pinned link to a
// published artifact still matches; the bucket-host form is accepted too.
func ArtifactPath(origin, rawURL string) string {
	o, err := url.Parse(origin)
	if err != nil || o.Host == "" {
		return ""
	}
	bucket := strings.Trim(o.Path, "/")
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || bucket == "" {
		return ""
	}
	var path string
	switch host := strings.ToLower(u.Hostname()); host {
	case strings.ToLower(o.Hostname()):
		rest, ok := strings.CutPrefix(u.Path, "/"+bucket+"/")
		if !ok {
			return ""
		}
		path = rest
	case strings.ToLower(bucket + "." + o.Hostname()):
		path = strings.TrimPrefix(u.Path, "/")
	default:
		return ""
	}
	return path
}
