//go:build js && wasm

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

type deviceOperation struct {
	robotArgs
	Action  string `json:"action"`
	App     string `json:"app,omitempty"`
	Image   string `json:"image,omitempty"`
	Version string `json:"version,omitempty"`
}
type fields = map[string]any

var appIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,255}$`)

// GetAgentVersion reads the installed distribution release on the device.
// Cloud inventory and app image versions use different fields.
func installedVersions(ctx context.Context, conn *grpcclient.AgentConnection) (fields, error) {
	v, err := conn.AgentService.GetAgentVersion(ctx, &pb.GetAgentVersionRequest{})
	if err != nil {
		return nil, err
	}
	out := fields{"agentVersion": v.GetVersion(), "os": v.GetOs(), "osVersion": v.GetOsVersion(), "deviceType": v.GetDeviceType(), "architecture": v.GetCpuArchitecture(), "osBuild": v.GetOsBuild()}
	info, e := v2.NewWendyDeviceInfoServiceClient(conn.Conn).GetDeviceInfo(ctx, &v2.GetDeviceInfoRequest{})
	kernel := ""
	if e == nil {
		kernel = info.GetKernelVersion()
	}
	release := v.GetOsVersion()
	if release != "" && (kernel == release || strings.Contains(strings.ToLower(release), "-tegra")) {
		kernel = release
		out["osVersion"] = ""
	}
	out["kernelVersion"] = kernel
	return out, nil
}

const catalog = "https://storage.googleapis.com/wendyos-images-public/"

func readCatalog(ctx context.Context, path string, out any) error {
	// The JSON media endpoint serves the same public manifest and supports browser CORS.
	endpoint := "https://storage.googleapis.com/storage/v1/b/wendyos-images-public/o/" + url.PathEscape(path) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("WendyOS catalog returned HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}

func stableOS(ctx context.Context, v *pb.GetAgentVersionResponse) (latest, artifact string, err error) {
	if !strings.EqualFold(v.GetOs(), "wendyos") {
		return "", "", errors.New("This device does not report WendyOS")
	}
	var master struct {
		Devices map[string]struct {
			Latest string
			Path   string `json:"manifest_path"`
		}
	}
	if err = readCatalog(ctx, "manifests/master.json", &master); err != nil {
		return
	}
	dev := master.Devices[v.GetDeviceType()]
	if dev.Path == "" || dev.Latest == "" {
		return "", "", fmt.Errorf("No stable release for device type %q", v.GetDeviceType())
	}
	var manifest struct {
		Versions map[string]struct {
			Default string `json:"ota_update_path"`
			NVME    string `json:"nvme_ota_update_path"`
		}
	}
	if err = readCatalog(ctx, dev.Path, &manifest); err != nil {
		return
	}
	item := manifest.Versions[dev.Latest]
	path := item.Default
	if v.GetStorageMedium() == "nvme" && item.NVME != "" {
		path = item.NVME
	}
	if path == "" {
		return "", "", errors.New("The stable release has no OTA artifact for this device")
	}
	return dev.Latest, catalog + path, nil
}
func osOperation(ctx context.Context, conn *grpcclient.AgentConnection, in deviceOperation) (any, error) {
	v, err := conn.AgentService.GetAgentVersion(ctx, &pb.GetAgentVersionRequest{})
	if err != nil {
		return nil, err
	}
	latest, artifact, err := stableOS(ctx, v)
	if err != nil {
		return nil, err
	}
	installed := strings.TrimPrefix(v.GetOsVersion(), "WendyOS-")
	if installed == "" {
		return nil, errors.New("The device did not report an installed OS release")
	}
	available := version.CompareVersions(latest, installed) > 0
	if in.Action == "check_os" {
		return fields{"installedVersion": v.GetOsVersion(), "latestVersion": latest, "updateAvailable": available}, nil
	}
	if in.Version != latest || !available {
		return nil, errors.New("The approved OS release is no longer an available upgrade; check the versions again")
	}
	stream, err := conn.AgentService.UpdateOS(ctx, &pb.UpdateOSRequest{ArtifactUrl: artifact})
	if err != nil {
		return nil, err
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return nil, fmt.Errorf("OS update outcome unverified; check update status after reconnecting: %w", err)
		}
		if f := msg.GetFailed(); f != nil {
			return nil, errors.New(f.GetErrorMessage())
		}
		if done := msg.GetCompleted(); done != nil {
			return fields{"status": "installation finished", "targetVersion": latest, "rebootRequired": done.GetRebootRequired()}, nil
		}
	}
}

func runDeviceOperation(ctx context.Context, conn *grpcclient.AgentConnection, in deviceOperation) (any, error) {
	if strings.HasPrefix(in.Action, "go2_") {
		return robotOperation(ctx, conn, in)
	}
	switch in.Action {
	case "versions":
		return installedVersions(ctx, conn)
	case "check_os", "update_os":
		return osOperation(ctx, conn, in)
	case "check_agent", "update_agent", "agent_update_status":
		client := v2.NewWendyAgentUpdateServiceClient(conn.Conn)
		return agentOperation(ctx, client, in)
	case "update_status":
		res, err := conn.AgentService.GetOSUpdateStatus(ctx, &pb.GetOSUpdateStatusRequest{})
		if err != nil {
			return nil, err
		}
		return fields{"hasResult": res.GetHasResult(), "record": json.RawMessage(protojson.Format(res))}, nil
	case "stats":
		return resourceSample(ctx, conn, in.App)
	}
	if !appIDPattern.MatchString(in.App) {
		return nil, errors.New("Invalid app ID")
	}
	switch in.Action {
	case "logs", "live_logs", "attach":
		return appOutput(ctx, conn, in)
	case "deploy":
		ref, err := reference.ParseNormalizedNamed(in.Image)
		if err != nil {
			return nil, fmt.Errorf("Invalid container image: %w", err)
		}
		ref = reference.TagNameOnly(ref)
		_, err = conn.ContainerService.CreateContainer(ctx, &pb.CreateContainerRequest{AppName: in.App, ImageName: ref.String()})
		return fields{"status": "created", "image": ref.String()}, err
	case "remove":
		_, err := conn.ContainerService.DeleteContainer(ctx, &pb.DeleteContainerRequest{AppName: in.App})
		return fields{"status": "removed"}, err
	case "stop", "restart", "start":
		if in.Action != "start" {
			_, err := conn.ContainerService.StopContainer(ctx, &pb.StopContainerRequest{AppName: in.App})
			if err != nil {
				return nil, err
			}
			if in.Action == "stop" {
				return fields{"status": "stopped"}, nil
			}
		}
		err := startDeviceApp(ctx, conn, in.App)
		if err != nil && in.Action == "restart" {
			return nil, fmt.Errorf("Stopped the app but could not verify start: %w", err)
		}
		return fields{"status": "started"}, err
	default:
		return nil, errors.New("Unknown device operation")
	}
}

func agentOperation(ctx context.Context, client v2.WendyAgentUpdateServiceClient, in deviceOperation) (fields, error) {
	var update *v2.OnlineUpdateStatus
	var err error
	if in.Action == "agent_update_status" {
		update, err = client.GetOnlineUpdateStatus(ctx, &v2.GetOnlineUpdateStatusRequest{})
	} else {
		update, err = client.CheckOnlineUpdate(ctx, &v2.CheckOnlineUpdateRequest{})
	}
	if err != nil {
		return nil, err
	}
	if in.Action == "update_agent" {
		if !update.GetUpdateAvailable() || in.Version == "" || update.GetLatestVersion() != in.Version {
			return nil, errors.New("The approved agent version is no longer an available update")
		}
		update, err = client.StartOnlineUpdate(ctx, &v2.StartOnlineUpdateRequest{Version: in.Version})
		if err != nil {
			return nil, err
		}
	}
	return fields{"installedVersion": update.GetInstalledVersion(), "latestVersion": update.GetLatestVersion(), "updateAvailable": update.GetUpdateAvailable(), "phase": update.GetPhase(), "detail": update.GetDetail()}, nil
}

func startDeviceApp(ctx context.Context, conn *grpcclient.AgentConnection, app string) error {
	stream, err := conn.ContainerService.StartContainer(ctx, &pb.StartContainerRequest{AppName: app})
	if err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if msg.GetStarted() != nil {
			return nil
		}
	}
}

func resourceSample(ctx context.Context, conn *grpcclient.AgentConnection, app string) (any, error) {
	sample := func() (*pb.GetResourceStatsResponse, error) {
		return conn.ContainerService.GetResourceStats(ctx, &pb.GetResourceStatsRequest{})
	}
	first, err := sample()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Second):
	}
	last, err := sample()
	if err != nil {
		return nil, err
	}
	elapsed := float64(time.Since(start))
	host := last.GetHost()
	previous := first.GetHost()
	out := fields{"memoryTotalBytes": host.GetMemTotalBytes(), "memoryAvailableBytes": host.GetMemAvailableBytes()}
	if host.GetCpuTotalJiffies() > previous.GetCpuTotalJiffies() && host.GetCpuIdleJiffies() >= previous.GetCpuIdleJiffies() {
		total := host.GetCpuTotalJiffies() - previous.GetCpuTotalJiffies()
		idle := host.GetCpuIdleJiffies() - previous.GetCpuIdleJiffies()
		if idle <= total {
			out["hostCpuPercent"] = 100 * float64(total-idle) / float64(total)
		}
	}
	counters := map[string]uint64{}
	for _, c := range first.GetContainers() {
		counters[c.GetAppName()] = c.GetCpuUsageNanos()
	}
	apps := []fields{}
	for _, c := range last.GetContainers() {
		if app != "" && c.GetAppName() != app {
			continue
		}
		row := fields{"app": c.GetAppName(), "memoryBytes": c.GetMemoryBytes()}
		if old, ok := counters[c.GetAppName()]; ok && c.GetCpuUsageNanos() >= old {
			row["cpuPercentOfOneCore"] = 100 * float64(c.GetCpuUsageNanos()-old) / elapsed
		}
		apps = append(apps, row)
	}
	out["containers"] = apps
	return out, nil
}

func appOutput(parent context.Context, conn *grpcclient.AgentConnection, in deviceOperation) (any, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var next func() (string, error)
	if in.Action != "attach" {
		n := int32(20)
		if in.Action == "live_logs" {
			n = 0
		}
		stream, err := conn.TelemetryService.StreamLogs(ctx, &pb.StreamLogsRequest{AppName: &in.App, LastN: &n, NoFollow: in.Action == "logs"})
		if err != nil {
			return nil, err
		}
		next = func() (string, error) {
			msg, err := stream.Recv()
			if err != nil {
				return "", err
			}
			if in.Action == "live_logs" && msg.GetIsHistory() {
				return "", nil
			}
			var b strings.Builder
			for _, r := range msg.GetLogs().GetResourceLogs() {
				for _, s := range r.GetScopeLogs() {
					for _, line := range s.GetLogRecords() {
						fmt.Fprintf(&b, "%s %s\n", line.GetSeverityText(), line.GetBody().GetStringValue())
						if b.Len() > 8192 {
							return b.String(), nil
						}
					}
				}
			}
			return b.String(), nil
		}
	} else {
		stream, err := conn.ContainerService.AttachContainer(ctx)
		if err != nil {
			return nil, err
		}
		if err := stream.Send(&pb.AttachContainerRequest{RequestType: &pb.AttachContainerRequest_AppName{AppName: in.App}}); err != nil {
			return nil, err
		}
		next = func() (string, error) {
			msg, err := stream.Recv()
			if err != nil {
				return "", err
			}
			return string(msg.GetStdoutOutput().GetData()) + string(msg.GetStderrOutput().GetData()), nil
		}
	}
	var b strings.Builder
	for b.Len() < 8192 {
		chunk, err := next()
		if err == io.EOF || status.Code(err) == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(chunk) > 8192-b.Len() {
			chunk = chunk[:8192-b.Len()]
		}
		b.WriteString(chunk)
	}
	return fields{"app": in.App, "output": strings.ToValidUTF8(b.String(), "�"), "byteLimitReached": b.Len() == 8192}, nil
}
