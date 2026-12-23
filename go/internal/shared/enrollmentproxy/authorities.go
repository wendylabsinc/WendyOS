package enrollmentproxy

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	"golang.org/x/crypto/acme"
)

func httpsAuthority(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("offline enrollment requires an absolute HTTPS endpoint")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port), nil
}

// Authorities contains the only CONNECT destinations the CLI will dial.
func Authorities(directory string) (map[string]string, error) {
	host, err := httpsAuthority(directory)
	if err != nil {
		return nil, err
	}
	allowed := map[string]string{host: host}
	if _, est := estcacerts.LiteIssuerEndpoint(directory); est != nil {
		host = net.JoinHostPort(strings.ToLower(est.Hostname()), "443")
		allowed[host] = host
	}
	return allowed, nil
}

// CheckDirectory rejects a directory whose advertised enrollment operation
// would be refused by the host, before Cloud can reserve a device identity.
func CheckDirectory(directory string, endpoints acme.Directory) error {
	allowed, err := Authorities(directory)
	if err != nil {
		return err
	}
	for _, endpoint := range []struct{ name, url string }{
		{"newNonce", endpoints.NonceURL}, {"newAccount", endpoints.RegURL}, {"newOrder", endpoints.OrderURL},
	} {
		host, err := httpsAuthority(endpoint.url)
		if err != nil {
			return fmt.Errorf("ACME directory advertises an invalid %s endpoint: %w", endpoint.name, err)
		}
		if _, ok := allowed[host]; !ok {
			return fmt.Errorf("ACME directory advertises %s on %q, outside the USB proxy's allowed destinations; use the canonical ACME directory URL", endpoint.name, host)
		}
	}
	return nil
}
