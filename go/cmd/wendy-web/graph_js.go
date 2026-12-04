//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall/js"
	"time"

	"github.com/coder/websocket"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
)

func (b *bridge) deviceDial(ctx context.Context, endpoint string) (net.Conn, error) {
	if b.auth == nil || b.auth.Settings == nil {
		return nil, errors.New("Initialize the Bridge worker before connecting")
	}
	location := js.Global().Get("location")
	u, err := url.Parse(location.Get("href").String())
	if err != nil {
		return nil, err
	}
	scheme := "wss"
	if u.Scheme == "http" && u.Hostname() == "localhost" {
		scheme = "ws"
	}
	q := url.Values{"org": {u.Query().Get("org")}}
	if endpoint != b.auth.Settings.CloudGRPC {
		target, err := cloudrelay.BrowserBrokerTarget(endpoint)
		if err != nil {
			return nil, err
		}
		q.Set("broker", strings.TrimSuffix(target, ":443"))
	}
	relay := url.URL{Scheme: scheme, Host: u.Host, Path: "/api/wendy-devices/tunnel", RawQuery: q.Encode()}
	ws, _, err := websocket.Dial(ctx, relay.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("Cloud WebSocket tunnel: %w", err)
	}
	return websocket.NetConn(ctx, ws, websocket.MessageBinary), nil
}

// A local production pairing forwards only graph RPCs to its pinned Cloud
// asset. The loopback token is short lived and only crosses the local socket.
func (b *bridge) pairedGraph(raw json.RawMessage) (any, error) {
	var p struct{ URL string }
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	origin := js.Global().Get("location").Get("origin").String()
	u, err := url.Parse(p.URL)
	if (origin != "http://localhost:5173" && origin != "http://localhost:15000") || err != nil || u.Scheme != "ws" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/graph" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("Invalid local graph pairing")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		return nil, errors.New("Graph client already connected")
	}
	life, stop := context.WithCancel(context.Background())
	conn, err := grpc.NewClient("passthrough:///paired-device", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		ws, _, err := websocket.Dial(ctx, p.URL, nil)
		if err != nil {
			return nil, err
		}
		return websocket.NetConn(life, ws, websocket.MessageBinary), nil
	}))
	if err != nil {
		stop()
		return nil, err
	}
	b.conn, b.life, b.close = grpcclient.NewFromConn(conn), life, stop
	return true, nil
}

func graphRequest(life context.Context, conn *grpcclient.AgentConnection, r request) (any, error) {
	ctx, cancel := context.WithTimeout(life, 90*time.Second)
	defer cancel()
	switch r.Method {
	case "data-sources":
		res, err := conn.DataService.Sources(ctx, &v2.DataSourcesRequest{})
		if err != nil {
			return nil, err
		}
		return json.RawMessage(protojson.Format(res)), nil
	case "data-telemetry":
		res, err := conn.ContainerService.GetResourceStats(ctx, &agentpb.GetResourceStatsRequest{})
		if err != nil {
			return nil, err
		}
		host := res.GetHost()
		if host.GetMemTotalBytes() <= 0 {
			return nil, errors.New("The agent reported no host memory measurement")
		}
		return map[string]any{
			"memory":         float64(host.GetMemTotalBytes()-host.GetMemAvailableBytes()) / (1 << 20),
			"memoryTotalMiB": float64(host.GetMemTotalBytes()) / (1 << 20),
			"cpuCount":       host.GetCpuCount(),
			"total":          fmt.Sprint(host.GetCpuTotalJiffies()),
			"idle":           fmt.Sprint(host.GetCpuIdleJiffies()),
		}, nil
	}
	var p struct{ App, Service, Stream string }
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, err
	}
	follow := r.Method == "data-follow"
	req := &v2.DataRecordingExportRequest{AppId: p.App, Service: p.Service, Stream: p.Stream, Checkpoint: follow}
	stream, err := conn.DataService.ExportRecording(ctx, req)
	if err != nil {
		return nil, err
	}
	var out graphResult
	var archive bytes.Buffer
	for {
		record, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if record.GetAppId() != p.App || record.GetService() != p.Service || record.GetStream() != p.Stream || record.Record == nil || record.StreamDescriptor == nil {
			return nil, errors.New("Device returned a record for a different or invalid stream")
		}
		if follow {
			if err := appendWDR(&archive, record); err != nil {
				return nil, err
			}
		}
		out.Records++
		if !out.project(record) {
			out.Skipped++
		}
	}
	out.finish()
	if follow && out.Records > 0 {
		tokens := stream.Trailer().Get("wendy-recording-checkpoint")
		if len(tokens) != 1 || tokens[0] == "" {
			return nil, errors.New("Device omitted the recording checkpoint")
		}
		buf := js.Global().Get("Uint8Array").New(archive.Len())
		js.CopyBytesToJS(buf, archive.Bytes())
		file, err := browserStorageCall("wendyGraphArchive", "export folder", "write", buf)
		if err != nil {
			return nil, err
		}
		out.File = file.String()
		_, err = conn.DataService.AcknowledgeRecordingExport(ctx, &v2.DataRecordingExportAckRequest{AppId: p.App, Service: p.Service, Stream: p.Stream, Checkpoint: tokens[0]})
		if err != nil {
			return nil, fmt.Errorf("saved %s; device acknowledgement failed: %w", out.File, err)
		}
	}
	return out, nil
}
