// Command agentprobe reads a scene entity's identity from the ordinary Wendy Agent API.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
)

func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("usage: agentprobe 127.0.0.1:port")
	}
	retry := backoff.DefaultConfig
	retry.MaxDelay = time.Second
	conn, err := grpc.NewClient("passthrough:///"+os.Args[1], grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: retry, MinConnectTimeout: time.Second}))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	info, err := agentpb.NewWendyAgentServiceClient(conn).GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}, grpc.WaitForReady(true))
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"rpc":           agentpb.WendyAgentService_GetAgentVersion_FullMethodName,
		"hostname":      info.GetHostname(),
		"version":       info.GetVersion(),
		"os":            info.GetOs(),
		"architecture":  info.GetCpuArchitecture(),
		"binary_sha256": info.GetBinarySha256(),
	})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
