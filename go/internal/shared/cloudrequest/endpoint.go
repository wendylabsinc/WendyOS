package cloudrequest

import (
	"net/url"
	"strings"
)

// PKISiblingHost rewrites a pki-core identity frontend into a sibling frontend
// (e.g. "acme") within the same PKI host family. A URL that is not an https
// identity frontend derives nothing, so the caller reports the deployment as
// unconfigured rather than guessing (WDY-2799).
func PKISiblingHost(identityEndpoint, label string) string {
	u, err := url.Parse(identityEndpoint)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(u.Host, "identity.")
	if !ok || rest == "" {
		return ""
	}
	return label + "." + rest
}
