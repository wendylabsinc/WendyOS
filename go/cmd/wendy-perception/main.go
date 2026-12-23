// wendy-perception runs the local multimodal state and attention service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception/sources"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8098", "HTTP listen address; non-loopback requires PERCEPTION_API_TOKEN")
	dir := flag.String("data-dir", "/data", "Persistent perception state directory")
	socket := flag.String("recording-socket", "", "Durable Wendy Data observations socket; defaults to WENDY_DATA_STREAM_DIR/observations.sock")
	checkURL := flag.String("check-url", "", "Verify a running service using labeled synthetic observations")
	query := flag.String("read-query", "", "Read local perception using a bounded JSON query")
	configPath := flag.String("config", "", "Perception JSON configuration; defaults to <data-dir>/perception.json when present")
	mediaPath := flag.String("media-config", "", "Media source configuration; defaults to <data-dir>/media.json when present")
	accelerator := flag.String("accelerator-plan", "", "Prepare and print a cpu, auto or tensorrt plan for the local media worker")
	flag.Parse()
	if *query != "" {
		return readQuery(*query, os.Getenv("PERCEPTION_API_TOKEN"), os.Stdout)
	}
	if *accelerator != "" {
		return acceleratorPlan(*accelerator, *dir)
	}
	if *checkURL != "" {
		return checkService(*checkURL, os.Getenv("PERCEPTION_API_TOKEN"), os.Stdout)
	}
	config := sources.Config{Version: 1}
	path := *configPath
	if path == "" {
		path = filepath.Join(*dir, "perception.json")
		if _, e := os.Stat(path); errors.Is(e, os.ErrNotExist) {
			path = "/etc/wendy-perception/perception.json"
		}
	}
	f, err := os.Open(path)
	if err == nil {
		config, err = sources.Parse(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("perception configuration: %w", err)
		}
	} else if *configPath != "" || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	token := os.Getenv("PERCEPTION_API_TOKEN")
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if (ip == nil || !ip.IsLoopback()) && len(token) < 32 {
		return errors.New("non-loopback listen requires a PERCEPTION_API_TOKEN of at least 32 bytes")
	}
	if *socket == "" {
		streamDir := os.Getenv("WENDY_DATA_STREAM_DIR")
		if streamDir == "" {
			return errors.New("WENDY_DATA_STREAM_DIR is missing; grant the observations durable stream")
		}
		*socket = filepath.Join(streamDir, "observations.sock")
	}
	store, err := perception.Open(filepath.Join(*dir, "perception.db"), perception.DefaultLimits())
	if err != nil {
		return err
	}
	defer store.Close()
	store.SetClock(time.Now)
	if id := os.Getenv("WENDY_APP_ID"); id != "" {
		if err := store.SetAppID(id); err != nil {
			return err
		}
	}
	if config.Memory != nil {
		if err := store.ConfigureMemory(*config.Memory); err != nil {
			return err
		}
	}
	for _, p := range config.Policies {
		if err := store.SetPolicy(p); err != nil {
			return err
		}
	}
	for _, r := range config.Expectations {
		if err := store.SetExpectation(r); err != nil {
			return err
		}
	}
	if err := store.ConfigureNotifications(config.Notifications); err != nil {
		return err
	}
	api := &perception.API{Store: store, Recorder: perception.WendyRecorder{Socket: *socket}, Token: token, Now: time.Now}
	api.EvidenceStreams = map[string]perception.WendyRecorder{}
	if streamDir := os.Getenv("WENDY_DATA_STREAM_DIR"); streamDir != "" {
		for _, kind := range []string{"frames", "audio"} {
			api.EvidenceStreams[kind] = perception.WendyRecorder{Socket: filepath.Join(streamDir, kind+".sock")}
		}
	}
	runner := &sources.Runner{Config: config, Accept: api.Accept, Env: os.Getenv}
	api.Sources = runner.Statuses
	server := &http.Server{Addr: *listen, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	failures := make(chan error, 3)
	sourcesDone := make(chan struct{})
	go func() {
		defer close(sourcesDone)
		if err := runner.Run(ctx); err != nil {
			failures <- err
		}
	}()
	tickDone := make(chan struct{})
	exportDone := make(chan struct{})
	notificationsDone := make(chan struct{})
	go func() {
		defer close(notificationsDone)
		sender := perception.SystemNotificationSender{Socket: os.Getenv("WENDY_SYSTEM_SOCKET")}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				_, _ = store.DeliverNotification(ctx, sender, now)
			}
		}
	}()
	go func() {
		defer close(exportDone)
		recorder := perception.WendyRecorder{Socket: filepath.Join(filepath.Dir(*socket), "timeline.sock")}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				for range 16 {
					written, err := store.ExportTimeline(ctx, recorder, now)
					if err != nil || !written {
						break
					}
				}
			}
		}
	}()
	go func() {
		defer close(tickDone)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := store.Tick(now); err != nil {
					failures <- fmt.Errorf("updating perception: %w", err)
					return
				}
			}
		}
	}()
	go func() { failures <- server.Serve(listener) }()
	mediaDone := make(chan struct{})
	go func() {
		defer close(mediaDone)
		path := *mediaPath
		if path == "" {
			path = filepath.Join(*dir, "media.json")
			if _, e := os.Stat(path); errors.Is(e, os.ErrNotExist) {
				path = "/etc/wendy-perception/media.json"
				if _, e := os.Stat(path); errors.Is(e, os.ErrNotExist) {
					return
				}
			}
		}
		address := listener.Addr().String()
		if ip == nil || ip.IsUnspecified() {
			_, port, _ := net.SplitHostPort(address)
			address = net.JoinHostPort("127.0.0.1", port)
		}
		command := exec.CommandContext(ctx, "python3", "-m", "media.runtime", "--config", path, "--api", "http://"+address)
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGTERM) }
		command.WaitDelay = 10 * time.Second
		if e := command.Run(); e != nil && ctx.Err() == nil {
			failures <- fmt.Errorf("media worker: %w", e)
		}
	}()
	log.Printf("wendy-perception listening on %s", listener.Addr())
	select {
	case <-ctx.Done():
	case err = <-failures:
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	shutdownErr := server.Shutdown(shutdown)
	if shutdownErr != nil {
		_ = server.Close()
	}
	<-tickDone
	<-exportDone
	<-notificationsDone
	<-sourcesDone
	<-mediaDone
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return errors.Join(err, shutdownErr)
}
