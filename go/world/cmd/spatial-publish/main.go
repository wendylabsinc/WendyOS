// spatial-publish performs bounded acquisition/publication through the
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

var errUnavailable = errors.New("spatial sensor API unavailable")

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
		return nil, errors.Join(errUnavailable, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, spatialcapture.MaxSourceBytes+1))
	if err != nil {
		return nil, errors.Join(errUnavailable, err)
	}
	if len(raw) > spatialcapture.MaxSourceBytes {
		return nil, spatialcapture.ErrSource
	}
	return raw, nil
}

type acquisition func(context.Context) ([]byte, []byte, error)
type submitter interface {
	Submit(context.Context, spatialcapture.Capture) (spatialcapture.Receipt, error)
}
type runResult struct {
	Published          int `json:"published"`
	SkippedUnavailable int `json:"skipped_unavailable"`
	SkippedStale       int `json:"skipped_stale"`
	SkippedDuplicate   int `json:"skipped_duplicate"`
}

// publishLoop keeps one commissioned publisher for the whole bounded run. A
// read failure may be skipped; a mutation with unknown outcome is never retried.
func publishLoop(ctx context.Context, cfg spatialcapture.Config, duration, interval time.Duration, acquire acquisition, publisher submitter, emit func(spatialcapture.Receipt) error) (result runResult, err error) {
	if ctx == nil || duration < 0 || duration > 5*time.Minute || interval < 125*time.Millisecond || interval > 10*time.Second || acquire == nil || publisher == nil || emit == nil {
		return result, spatialcapture.ErrSource
	}
	continuous := duration > 0
	limit := duration
	if !continuous {
		limit = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if e := runCtx.Err(); e != nil {
			if continuous && ctx.Err() == nil {
				return result, nil
			}
			return result, e
		}
		sensors, blueprint, e := acquire(runCtx)
		if e != nil {
			if runCtx.Err() != nil && continuous && ctx.Err() == nil {
				return result, nil
			}
			if !continuous || !errors.Is(e, errUnavailable) {
				return result, e
			}
			result.SkippedUnavailable++
		} else {
			ready, e := spatialcapture.SourceReady(sensors, blueprint, cfg)
			if e != nil {
				return result, e
			}
			if !ready {
				if !continuous {
					return result, errUnavailable
				}
				result.SkippedUnavailable++
			} else {
				captures, e := spatialcapture.Convert(sensors, blueprint, cfg)
				if e != nil {
					return result, e
				}
				if len(captures) == 0 && !continuous {
					return result, errUnavailable
				}
				for _, capture := range captures {
					receipt, e := publisher.Submit(runCtx, capture)
					if e != nil {
						if runCtx.Err() != nil && continuous && ctx.Err() == nil && !errors.Is(e, spatialcapture.ErrUncertain) {
							return result, nil
						}
						if continuous && errors.Is(e, spatialcapture.ErrStale) {
							result.SkippedStale++
							continue
						}
						if continuous && errors.Is(e, spatialcapture.ErrDuplicate) {
							result.SkippedDuplicate++
							continue
						}
						return result, e
					}
					result.Published++
					if e := emit(receipt); e != nil {
						return result, fmt.Errorf("receipt output failed; publication may already be committed: %w", e)
					}
				}
			}
		}
		if !continuous {
			return result, nil
		}
		// Fixed delay after each bounded batch avoids catch-up bursts after a
		// slow upload. No more than one batch can be in flight.
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-runCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, nil
		}
	}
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
	duration := flags.Duration("duration", 0, "bounded continuous run, at most 5m; zero publishes one batch")
	interval := flags.Duration("interval", 500*time.Millisecond, "delay between batches, 125ms to 10s")
	if flags.Parse(os.Args[1:]) != nil || flags.NArg() != 0 || *path == "" || *duration < 0 || *duration > 5*time.Minute || *interval < 125*time.Millisecond || *interval > 10*time.Second {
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
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 2 * time.Second, MaxResponseHeaderBytes: 16 << 10}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return spatialcapture.ErrSource }}
	publisher, err := spatialcapture.NewPublisher(appv1.NewWorldAppServiceClient(conn))
	if err != nil {
		return 1
	}
	output := json.NewEncoder(os.Stdout)
	acquire := func(ctx context.Context) ([]byte, []byte, error) {
		blueprint, err := fetch(ctx, client, cfg.BlueprintURL)
		if err != nil {
			return nil, nil, err
		}
		sensors, err := fetch(ctx, client, cfg.SensorsURL)
		return sensors, blueprint, err
	}
	result, err := publishLoop(parent, cfg.Capture, *duration, *interval, acquire, publisher, func(receipt spatialcapture.Receipt) error { return output.Encode(receipt) })
	if err != nil {
		fmt.Fprintln(os.Stderr, "spatial publisher stopped:", err)
		return 1
	}
	if *duration > 0 {
		_ = json.NewEncoder(os.Stderr).Encode(result)
	}
	return 0
}
func main() { os.Exit(run()) }
