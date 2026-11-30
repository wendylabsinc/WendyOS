package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

type fakeLiteHardwareClient struct {
	deviceInfo    *liteclient.DeviceInfo
	deviceInfoErr error
	buildInfo     *liteclient.BuildInfo
	buildInfoErr  error
	manifest      *sensorlinkpb.SensorManifest
	closed        bool
}

func (f *fakeLiteHardwareClient) GetDeviceInfo(time.Duration) (*liteclient.DeviceInfo, error) {
	return f.deviceInfo, f.deviceInfoErr
}

func (f *fakeLiteHardwareClient) GetBuildInfo(time.Duration) (*liteclient.BuildInfo, error) {
	return f.buildInfo, f.buildInfoErr
}

func (f *fakeLiteHardwareClient) GetSensorManifest(time.Duration) (*sensorlinkpb.SensorManifest, error) {
	return f.manifest, nil
}

func (f *fakeLiteHardwareClient) Close() error {
	f.closed = true
	return nil
}

func fakeLiteHardware() *fakeLiteHardwareClient {
	return &fakeLiteHardwareClient{
		deviceInfo: &liteclient.DeviceInfo{
			OS: "wendy-lite", OSVersion: "1.4.0", CPUArchitecture: "xtensa",
			Target: "esp32s3", Board: "m5_stamp_s3", WasmAppSupport: false, NativeAppSupport: true,
		},
		buildInfo: &liteclient.BuildInfo{
			OSVersion:    "1.4.0",
			BuildProfile: `{"board":"m5_stamp_s3","app_type":"native","psram":true}`,
			BuildTool:    "idf-v6.0.3",
		},
		manifest: &sensorlinkpb.SensorManifest{Sensors: []*sensorlinkpb.SensorDescriptor{
			{ChannelId: 1, InputId: 1, Name: "camera", Format: &sensorlinkpb.SensorDescriptor_Video{
				Video: &sensorlinkpb.VideoFormat{Codec: sensorlinkpb.VideoFormat_MJPEG, Width: 640, Height: 480, Fps: 15},
			}},
			{ChannelId: 2, InputId: 2, Name: "mic", Format: &sensorlinkpb.SensorDescriptor_Audio{
				Audio: &sensorlinkpb.AudioFormat{Codec: sensorlinkpb.AudioFormat_PCM_S16LE, SampleRate: 16000, Channels: 1},
			}},
			{ChannelId: 3, InputId: 3, Name: "imu", Format: &sensorlinkpb.SensorDescriptor_Sensor{
				Sensor: &sensorlinkpb.SensorFormat{Schema: "wendy.imu.v1", RateHz: 100, SampleBytes: 24},
			}, Source: &sensorlinkpb.SensorSource{PairingKey: "pk-1", ChannelId: 7}},
		}},
	}
}

// runLiteHardware runs the Lite hardware list against client and returns
// what it printed and whether it connected.
func runLiteHardware(t *testing.T, client *fakeLiteHardwareClient, asJSON bool, category string) (string, bool, error) {
	t.Helper()
	prevConnect, prevJSON := connectLiteHardwareFn, jsonOutput
	t.Cleanup(func() { connectLiteHardwareFn, jsonOutput = prevConnect, prevJSON })
	connected := false
	connectLiteHardwareFn = func(context.Context, *SelectedDevice) (liteHardwareClient, error) {
		connected = true
		return client, nil
	}
	jsonOutput = asJSON
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	target := &SelectedDevice{External: &models.ExternalDevice{ID: "wendy-lite:abc", DisplayName: "Stamp", ProviderKey: "wendy-lite"}}
	err := listLiteHardware(cmd, target, category)
	return out.String(), connected, err
}

func TestLiteHardwareListText(t *testing.T) {
	client := fakeLiteHardware()
	out, _, err := runLiteHardware(t, client, false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"wendy-lite 1.4.0", "xtensa", "esp32s3", "m5_stamp_s3", "idf-v6.0.3",
		"MJPEG 640x480 @15fps", "PCM_S16LE 16000 Hz, 1 ch", "wendy.imu.v1 100 Hz, 24 B/sample", "pk-1 ch 7",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// Profile keys are sorted, one per line, non-strings JSON-encoded.
	appType, board, psram := strings.Index(out, "app_type:"), strings.Index(out, "board:"), strings.Index(out, "psram:")
	if appType < 0 || board < 0 || psram < 0 || !(appType < board && board < psram) {
		t.Errorf("profile keys missing or unsorted:\n%s", out)
	}
	if !strings.Contains(out[psram:], "true") {
		t.Errorf("psram value missing:\n%s", out)
	}
	if !client.closed {
		t.Error("client was not closed")
	}
}

func TestLiteHardwareListJSON(t *testing.T) {
	out, _, err := runLiteHardware(t, fakeLiteHardware(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		DeviceInfo struct {
			Target           string `json:"target"`
			NativeAppSupport bool   `json:"native_app_support"`
		} `json:"device_info"`
		BuildInfo *struct {
			OSVersion    string         `json:"os_version"`
			BuildProfile map[string]any `json:"build_profile"`
			BuildTool    string         `json:"build_tool"`
		} `json:"build_info"`
		SensorManifest struct {
			Sensors []map[string]any `json:"sensors"`
		} `json:"sensor_manifest"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if got.DeviceInfo.Target != "esp32s3" || !got.DeviceInfo.NativeAppSupport {
		t.Errorf("device_info = %+v", got.DeviceInfo)
	}
	if got.BuildInfo == nil || got.BuildInfo.BuildProfile["board"] != "m5_stamp_s3" || got.BuildInfo.BuildTool != "idf-v6.0.3" {
		t.Errorf("build_info = %+v", got.BuildInfo)
	}
	if len(got.SensorManifest.Sensors) != 3 {
		t.Errorf("sensor_manifest has %d sensors, want 3:\n%s", len(got.SensorManifest.Sensors), out)
	}
}

func TestLiteHardwareListOnFirmwareWithoutBuildInfo(t *testing.T) {
	client := fakeLiteHardware()
	client.buildInfo, client.buildInfoErr = nil, fmt.Errorf("query: %w", liteclient.ErrBuildInfoUnsupported)

	out, _, err := runLiteHardware(t, client, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not reported by this firmware") || !strings.Contains(out, "esp32s3") || !strings.Contains(out, "camera") {
		t.Errorf("unexpected output:\n%s", out)
	}

	out, _, err = runLiteHardware(t, client, true, "")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if string(got["build_info"]) != "null" {
		t.Errorf("build_info = %s, want null", got["build_info"])
	}
}

func TestLiteHardwareListBuildProfileNotJSON(t *testing.T) {
	client := fakeLiteHardware()
	client.buildInfo.BuildProfile = "custom"

	out, _, err := runLiteHardware(t, client, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"build_profile": "custom"`) {
		t.Errorf("raw profile not kept:\n%s", out)
	}
}

func TestLiteHardwareListRejectsCategory(t *testing.T) {
	_, connected, err := runLiteHardware(t, fakeLiteHardware(), false, "gpu")
	if err == nil || !strings.Contains(err.Error(), "--category") {
		t.Fatalf("err = %v, want a --category error", err)
	}
	if connected {
		t.Error("connected despite the unsupported flag")
	}
}

func TestLiteHardwareListErrors(t *testing.T) {
	deviceErr := errors.New("link lost")
	client := fakeLiteHardware()
	client.deviceInfoErr = deviceErr
	if _, _, err := runLiteHardware(t, client, false, ""); !errors.Is(err, deviceErr) {
		t.Errorf("err = %v, want %v", err, deviceErr)
	}

	buildErr := errors.New("bad state")
	client = fakeLiteHardware()
	client.buildInfoErr = buildErr
	if _, _, err := runLiteHardware(t, client, false, ""); !errors.Is(err, buildErr) {
		t.Errorf("err = %v, want %v", err, buildErr)
	}
	if !client.closed {
		t.Error("client was not closed after an error")
	}
}
