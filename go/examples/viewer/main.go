// Command viewer reads {tenant, asset, login, id} JSON from stdin and sends
// Annex B video to stdout. Pipe to ffplay -f h264 -i - for playback.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/wendylabsinc/wendy/go/viewer"
	"os"
	"os/signal"
	"time"
)

func run() error {
	var cfg struct {
		Tenant, Asset, ID string
		Login             json.RawMessage
	}
	if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
		return err
	}
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt)
	defer done()
	setup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d, err := viewer.Connect(setup, cfg.Login, cfg.Tenant, cfg.Asset)
	if err != nil {
		return err
	}
	defer d.Close()
	cams, err := d.Cameras(setup)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(os.Stderr).Encode(cams); err != nil {
		return err
	}
	s, err := d.Open(ctx, cfg.ID)
	if err != nil {
		return err
	}
	defer s.Close()
	for {
		data, err := s.Next()
		if err != nil {
			return err
		}
		if _, err = os.Stdout.Write(data); err != nil {
			return err
		}
	}
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, viewer.Failure(err))
		os.Exit(1)
	}
}
