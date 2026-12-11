package commands

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type dataReaderOptions struct {
	tenant, readerURL, cert, key, ca string
}

// This matches the Data operator's Tenant.spec.slug DNS label.
var dataTenantSlug = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)

func (o *dataReaderOptions) origin() (string, error) {
	tenant, address := o.tenant, o.readerURL
	if tenant == "" && address == "" {
		address = os.Getenv("WENDY_DATA_READER_URL")
		tenant = os.Getenv("WENDY_DATA_TENANT_SLUG")
	}
	if address != "" {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", errors.New("--reader-url must be an HTTPS origin such as https://acme.reader.data.wendy.dev")
		}
		return "https://" + u.Host, nil
	}
	if tenant == "" {
		return "", errors.New("set --tenant or WENDY_DATA_TENANT_SLUG to your Wendy Data tenant slug")
	}
	if !dataTenantSlug.MatchString(tenant) {
		return "", errors.New("invalid Wendy Data tenant slug: use a lowercase DNS label of 1–40 characters")
	}
	return "https://" + tenant + ".reader.data.wendy.dev", nil
}

func (o *dataReaderOptions) client() (*http.Client, error) {
	certPath := cmp.Or(o.cert, os.Getenv("WENDY_DATA_READER_CERT"))
	keyPath := cmp.Or(o.key, os.Getenv("WENDY_DATA_READER_KEY"))
	if certPath == "" || keyPath == "" {
		return nil, errors.New("hosted reads require a tenant service certificate and key: set --cert and --key or WENDY_DATA_READER_CERT and WENDY_DATA_READER_KEY")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("loading Wendy Data service certificate and key: %w", err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	if path := cmp.Or(o.ca, os.Getenv("WENDY_DATA_READER_CA")); path != "" {
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading Wendy Data server CA: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("Wendy Data server CA file contains no certificates")
		}
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, TLSClientConfig: cfg, TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second, DisableCompression: true,
		},
		// The service certificate belongs to the configured endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func newDataCloudCmd() *cobra.Command {
	o := &dataReaderOptions{}
	cmd := &cobra.Command{Use: "cloud", Short: "Find and read episodes uploaded to Wendy Data"}
	f := cmd.PersistentFlags()
	f.StringVar(&o.tenant, "tenant", "", "Data tenant slug (WENDY_DATA_TENANT_SLUG)")
	f.StringVar(&o.readerURL, "reader-url", "", "HTTPS reader origin (WENDY_DATA_READER_URL)")
	f.StringVar(&o.cert, "cert", "", "Service certificate PEM path, including intermediates (WENDY_DATA_READER_CERT)")
	f.StringVar(&o.key, "key", "", "Service private key PEM path (WENDY_DATA_READER_KEY)")
	f.StringVar(&o.ca, "ca", "", "Server CA PEM path, defaults to system trust (WENDY_DATA_READER_CA)")
	cmd.MarkFlagsMutuallyExclusive("tenant", "reader-url")

	episodes := &cobra.Command{Use: "episodes", Short: "Find one page of indexed episodes", Args: cobra.NoArgs}
	q := episodes.Flags()
	q.String("asset", "", "Exact device certificate name (the device UUID for current Cloud enrollments)")
	q.String("campaign", "", "Campaign name")
	q.String("trigger", "", "Trigger")
	q.String("state", "", "Episode state")
	q.String("from", "", "Inclusive start time, RFC 3339 or Unix nanoseconds")
	q.String("to", "", "Inclusive end time, RFC 3339 or Unix nanoseconds")
	q.Bool("has-predictions", false, "Filter by presence of predictions")
	q.Int("limit", 50, "Episodes per page (1–200)")
	q.String("cursor", "", "Next-page cursor from the preceding response")
	episodes.RunE = func(cmd *cobra.Command, args []string) error {
		query := url.Values{}
		for _, name := range []string{"asset", "campaign", "trigger", "state", "from", "to", "has-predictions", "limit", "cursor"} {
			if flag := q.Lookup(name); flag.Changed {
				query.Set(strings.ReplaceAll(name, "-", "_"), flag.Value.String())
			}
		}
		return o.readJSON(cmd, "/v1/episodes", query)
	}

	cmd.AddCommand(episodes, &cobra.Command{
		Use: "facets", Short: "List available catalogue filter values", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return o.readJSON(cmd, "/v1/facets", nil) },
	})
	for _, endpoint := range []struct{ use, short, suffix string }{
		{"inspect", "Read indexed episode metadata", ""},
		{"files", "List recorded file paths and checksums", "/files"},
		{"predictions", "Read the episode prediction summary", "/predictions"},
	} {
		cmd.AddCommand(&cobra.Command{
			Use: endpoint.use + " <episode>", Short: endpoint.short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				path, err := readerEpisodePath(args[0])
				if err != nil {
					return err
				}
				return o.readJSON(cmd, path+endpoint.suffix, nil)
			},
		})
	}

	var output string
	download := &cobra.Command{
		Use: "download <episode> <path>", Short: "Stream a recorded file to stdout or save it to a new file",
		Args: cobra.ExactArgs(2), Annotations: map[string]string{textByDefault: "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := readerEpisodePath(args[0])
			if err != nil {
				return err
			}
			if !fs.ValidPath(args[1]) || args[1] == "." {
				return errors.New("expected a relative file path from 'wendy data cloud files'")
			}
			if (output == "" || output == "-") && jsonOutput {
				return errors.New("use --output to save the file when requesting a JSON download receipt")
			}
			return o.download(cmd, path+"/files/"+url.QueryEscape(args[1]), output)
		},
	}
	download.Flags().StringVarP(&output, "output", "o", "", "Save to a new file instead of streaming bytes to stdout")
	cmd.AddCommand(download)
	return cmd
}

func readerEpisodePath(id string) (string, error) {
	if !fs.ValidPath(id) || id == "." || strings.Contains(id, "/") {
		return "", errors.New("expected a single episode ID from 'wendy data cloud episodes'")
	}
	// The reader decodes path components using query escaping, including '+' as space.
	return "/v1/episodes/" + url.QueryEscape(id), nil
}

func (o *dataReaderOptions) get(cmd *cobra.Command, path string, query url.Values, consume func(io.Reader) error) error {
	origin, err := o.origin()
	if err != nil {
		return err
	}
	client, err := o.client()
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, origin+path, nil)
	if err != nil {
		return err
	}
	req.URL.RawQuery = query.Encode()
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("calling Wendy Data reader: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var problem struct{ Error string }
		if err == nil && json.Unmarshal(raw, &problem) == nil && problem.Error != "" {
			return fmt.Errorf("Wendy Data reader returned %s: %q", resp.Status, problem.Error)
		}
		return fmt.Errorf("Wendy Data reader returned %s", resp.Status)
	}
	return consume(resp.Body)
}

func (o *dataReaderOptions) readJSON(cmd *cobra.Command, path string, query url.Values) error {
	return o.get(cmd, path, query, func(body io.Reader) error {
		var document json.RawMessage
		if err := json.NewDecoder(body).Decode(&document); err != nil {
			return fmt.Errorf("invalid Wendy Data catalogue response: %w", err)
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		if !jsonOutput {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(document)
	})
}

func (o *dataReaderOptions) download(cmd *cobra.Command, path, output string) error {
	return o.get(cmd, path, nil, func(body io.Reader) error {
		if output == "" || output == "-" {
			_, err := io.Copy(cmd.OutOrStdout(), body)
			return err
		}
		size, err := saveCloudEpisodeFile(output, body)
		if err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Path string `json:"path"`
				Size int64  `json:"size_bytes"`
			}{output, size})
		}
		return nil
	})
}

// Publish complete downloads atomically, retaining any file already at the destination.
func saveCloudEpisodeFile(output string, body io.Reader) (int64, error) {
	if _, err := os.Lstat(output); err == nil {
		return 0, fmt.Errorf("%s: %w", output, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(output), ".wendy-download-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	size, copyErr := io.Copy(tmp, body)
	if err := errors.Join(copyErr, tmp.Close()); err != nil {
		return 0, err
	}
	return size, os.Link(tmp.Name(), output)
}
