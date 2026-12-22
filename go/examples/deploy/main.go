// Command deploy reads one JSON object containing tenant, asset, exported login,
// app and image from stdin. It creates and starts the supplied image on the
// selected asset. Use a disposable target. The app remains running on exit.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/deviceclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func run(ctx context.Context) error {
	var cfg struct {
		Tenant, Asset, App, Image string
		Login                     json.RawMessage
	}
	if err := json.NewDecoder(os.Stdin).Decode(&cfg); err != nil {
		return err
	}
	if cfg.Tenant == "" || cfg.Asset == "" || cfg.App == "" || cfg.Image == "" {
		return errors.New("tenant, asset, app and image required")
	}
	login, err := deviceclient.ParseLogin(cfg.Login, cfg.Tenant)
	if err != nil {
		return err
	}
	if login.Due(time.Now()) {
		return deviceclient.ErrSignIn
	}
	cloud, err := login.Client()
	if err != nil {
		return err
	}
	defer cloud.Close()
	conn, err := cloud.Agent(ctx, cfg.Asset)
	if err != nil {
		return err
	}
	defer conn.Close()
	client := pb.NewWendyContainerServiceClient(conn)
	manifest, err := json.Marshal(map[string]string{"appId": cfg.App})
	if err != nil {
		return err
	}
	result, err := deploy.Run(ctx, client, &pb.CreateContainerRequest{AppName: cfg.App, ImageName: cfg.Image, AppConfig: manifest}, deploy.Options{})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err := run(ctx)
	cancel()
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
