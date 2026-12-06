// spatial-publish performs one bounded acquisition/publication through the
// standard commissioned World app socket. It does not expose a host bypass.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/liveapp"
	"github.com/wendylabsinc/wendy/go/world/production/spatialcapture"
)

type config struct {
	Capture      spatialcapture.Config `json:"capture"`
	SensorsURL   string                `json:"sensors_url"`
	BlueprintURL string                `json:"blueprint_url"`
}

func endpoint(raw, path string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return spatialcapture.ErrSource
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() || u.Scheme != "http" || u.User != nil || u.Port() == "" || u.Path != path || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return spatialcapture.ErrSource
	}
	return nil
}
func fetch(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, spatialcapture.ErrSource
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, spatialcapture.MaxSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > spatialcapture.MaxSourceBytes {
		return nil, spatialcapture.ErrSource
	}
	return raw, nil
}
func load(path string) (config, error) {
	var cfg config
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return cfg, spatialcapture.ErrSource
	}
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 65537))
	d.DisallowUnknownFields()
	if err := d.Decode(&cfg); err != nil {
		return cfg, err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return cfg, spatialcapture.ErrSource
	}
	if endpoint(cfg.SensorsURL, "/api/sensors") != nil || endpoint(cfg.BlueprintURL, "/api/map") != nil {
		return cfg, spatialcapture.ErrSource
	}
	return cfg, nil
}
func run() int {
	flags := flag.NewFlagSet("spatial-publish", flag.ContinueOnError)
	path := flags.String("config", "", "absolute JSON config containing capture commissioning metadata and loopback API URLs")
	if flags.Parse(os.Args[1:]) != nil || flags.NArg() != 0 || *path == "" {
		return 2
	}
	cfg, err := load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spatial capture configuration refused")
		return 2
	}
	conn, err := liveapp.Dial(os.Getenv("WENDY_WORLD_SOCKET"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "explicit commissioned World Unix socket required")
		return 2
	}
	defer conn.Close()
	parent, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(parent, 10*time.Second)
	defer stop()
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 2 * time.Second, MaxResponseHeaderBytes: 16 << 10}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return spatialcapture.ErrSource }}
	blueprint, err := fetch(ctx, client, cfg.BlueprintURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "blueprint acquisition refused")
		return 1
	}
	sensors, err := fetch(ctx, client, cfg.SensorsURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sensor acquisition refused")
		return 1
	}
	captures, err := spatialcapture.Convert(sensors, blueprint, cfg.Capture)
	if err != nil || len(captures) == 0 {
		fmt.Fprintln(os.Stderr, "no valid spatial capture:", err)
		return 1
	}
	publisher, err := spatialcapture.NewPublisher(appv1.NewWorldAppServiceClient(conn))
	if err != nil {
		return 1
	}
	output := json.NewEncoder(os.Stdout)
	for _, capture := range captures {
		receipt, err := publisher.Submit(ctx, capture)
		if err != nil {
			fmt.Fprintln(os.Stderr, "spatial publisher stopped:", err)
			return 1
		}
		if err := output.Encode(receipt); err != nil {
			fmt.Fprintln(os.Stderr, "receipt output failed; publication may already be committed")
			return 1
		}
	}
	return 0
}
func main() { os.Exit(run()) }
