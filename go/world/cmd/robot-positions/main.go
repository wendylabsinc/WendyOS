// robot-positions reads fresh commissioned robot positions through World's
// private app socket. Optional relay supplies estimates to a local simulator;
// it never creates or accepts a motion task.
package main

import (
	"bytes"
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
	"github.com/wendylabsinc/wendy/go/world/production/jws"
	"github.com/wendylabsinc/wendy/go/world/production/liveapp"
	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
	"golang.org/x/sys/unix"
)

func loadConfig(path string) (robotspatial.Config, error) {
	var cfg robotspatial.Config
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return cfg, robotspatial.ErrRefused
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return cfg, err
	}
	f := os.NewFile(uintptr(fd), "robot-position-config")
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() < 1 || st.Size() > 128<<10 {
		return cfg, robotspatial.ErrRefused
	}
	raw, err := io.ReadAll(io.LimitReader(f, (128<<10)+1))
	if err != nil || len(raw) > 128<<10 || jws.DecodeStrict(raw, &cfg) != nil {
		return cfg, robotspatial.ErrRefused
	}
	return cfg, nil
}

func relayEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return robotspatial.ErrRefused
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() || u.Scheme != "http" || u.User != nil || u.Port() == "" || u.Path != "/api/peers" || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return robotspatial.ErrRefused
	}
	return nil
}

func relay(ctx context.Context, client *http.Client, address, token, generation string, pair robotspatial.Pair) error {
	if relayEndpoint(address) != nil || token == "" || generation == "" {
		return robotspatial.ErrRefused
	}
	raw, err := json.Marshal(struct {
		Generation string            `json:"task_generation"`
		Pair       robotspatial.Pair `json:"pair"`
	}{generation, pair})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
	if readErr != nil || len(body) > 65536 {
		return robotspatial.ErrRefused
	}
	if response.StatusCode == http.StatusConflict {
		var result struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(body, &result) == nil && result.Code == "peer_position_unavailable" {
			return robotspatial.ErrUnavailable
		}
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("peer relay refused: HTTP %d", response.StatusCode)
	}
	return nil
}

func run() int {
	f := flag.NewFlagSet("robot-positions", flag.ContinueOnError)
	path := f.String("config", "", "absolute protected commissioning JSON path")
	op := f.String("operation", "list", "list, get, nearby or pair")
	robot := f.String("robot", "", "robot ID, or requester for pair")
	peer := f.String("peer", "", "helper ID for pair")
	radius := f.Float64("radius", 5, "nearby radius in metres")
	duration := f.Duration("duration", 0, "continuous query duration, up to 5m; zero queries once")
	interval := f.Duration("interval", 250*time.Millisecond, "poll delay, 125ms to 10s")
	relayURL := f.String("relay-url", "", "optional loopback /api/peers for pair; requires PEER_BRIDGE_TOKEN")
	generation := f.String("generation", "", "simulator task generation for relay")
	if f.Parse(os.Args[1:]) != nil || f.NArg() != 0 || *path == "" || *duration < 0 || *duration > 5*time.Minute || *interval < 125*time.Millisecond || *interval > 10*time.Second {
		return 2
	}
	if *op != "list" && *op != "get" && *op != "nearby" && *op != "pair" || *op != "list" && *robot == "" || *op == "pair" && *peer == "" {
		return 2
	}
	if *relayURL != "" && (*op != "pair" || relayEndpoint(*relayURL) != nil || *generation == "" || os.Getenv("PEER_BRIDGE_TOKEN") == "") {
		return 2
	}
	cfg, err := loadConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "robot commissioning refused:", err)
		return 2
	}
	conn, err := liveapp.Dial(os.Getenv("WENDY_WORLD_SOCKET"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "explicit commissioned World Unix socket required")
		return 2
	}
	defer conn.Close()
	s, err := robotspatial.New(cfg, appv1.NewWorldAppServiceClient(conn))
	if err != nil {
		fmt.Fprintln(os.Stderr, "robot commissioning refused:", err)
		return 2
	}
	defer s.Close()
	parent, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	limit := *duration
	if limit == 0 {
		limit = 10 * time.Second
	}
	ctx, stop := context.WithTimeout(parent, limit)
	defer stop()
	transport := &http.Transport{Proxy: nil, ResponseHeaderTimeout: time.Second, MaxResponseHeaderBytes: 16 << 10}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return robotspatial.ErrRefused }}
	output := json.NewEncoder(os.Stdout)
	for {
		var result any
		switch *op {
		case "list":
			result, err = s.List(ctx)
		case "get":
			result, err = s.Get(ctx, *robot)
		case "nearby":
			result, err = s.Nearby(ctx, *robot, *radius)
		case "pair":
			var pair robotspatial.Pair
			pair, err = s.QueryPair(ctx, *robot, *peer)
			result = pair
			if err == nil && *relayURL != "" {
				err = relay(ctx, client, *relayURL, os.Getenv("PEER_BRIDGE_TOKEN"), *generation, pair)
			}
		}
		if err != nil {
			if ctx.Err() != nil && *duration > 0 && parent.Err() == nil {
				return 0
			}
			if !errors.Is(err, robotspatial.ErrUnavailable) || *duration == 0 {
				fmt.Fprintln(os.Stderr, "robot position read stopped:", err)
				return 1
			}
			result = map[string]string{"status": "unavailable"}
		}
		if output.Encode(result) != nil {
			return 1
		}
		if *duration == 0 {
			return 0
		}
		timer := time.NewTimer(*interval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			if parent.Err() != nil {
				return 1
			}
			return 0
		}
	}
}
func main() { os.Exit(run()) }
