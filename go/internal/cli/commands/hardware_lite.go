package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/protobuf/encoding/protojson"
)

// liteHardwareTimeout bounds the wait for each WendyCom response.
const liteHardwareTimeout = 3 * time.Second

type liteHardwareClient interface {
	GetDeviceInfoContext(context.Context, time.Duration) (*liteclient.DeviceInfo, error)
	GetBuildInfoContext(context.Context, time.Duration) (*liteclient.BuildInfo, error)
	GetSensorManifestContext(context.Context, time.Duration) (*sensorlinkpb.SensorManifest, error)
	Close() error
}

// A Lite selection carries no open connection, so the command opens the
// provider's authenticated WendyCom connection itself.
var connectLiteHardwareFn = func(ctx context.Context, target *SelectedDevice) (liteHardwareClient, error) {
	p, ok := target.Provider.(*providers.MicroWendyProvider)
	if !ok {
		return nil, fmt.Errorf("selected device has no Wendy Lite provider")
	}
	return p.ConnectSensorLinkContext(ctx, *target.External)
}

// liteHardware is what a Wendy Lite device reports about its hardware.
// buildInfo is nil when the firmware is older than get_build_info.
type liteHardware struct {
	deviceInfo *liteclient.DeviceInfo
	buildInfo  *liteclient.BuildInfo
	manifest   *sensorlinkpb.SensorManifest
}

func listLiteHardware(cmd *cobra.Command, target *SelectedDevice, category string) error {
	if category != "" {
		return fmt.Errorf("--category is not supported on Wendy Lite devices")
	}
	name := target.External.DisplayName
	if name == "" {
		name = target.External.ID
	}
	cliLogln("Connecting to %s...", tui.StripControl(name))
	ctx := cmd.Context()
	client, err := connectLiteHardwareFn(ctx, target)
	if err != nil {
		return err
	}
	defer client.Close()

	var hw liteHardware
	if hw.deviceInfo, err = client.GetDeviceInfoContext(ctx, liteHardwareTimeout); err != nil {
		return fmt.Errorf("getting device info: %w", err)
	}
	if hw.buildInfo, err = client.GetBuildInfoContext(ctx, liteHardwareTimeout); err != nil {
		if !errors.Is(err, liteclient.ErrBuildInfoUnsupported) {
			return fmt.Errorf("getting build info: %w", err)
		}
		hw.buildInfo = nil
	}
	if hw.manifest, err = client.GetSensorManifestContext(ctx, liteHardwareTimeout); err != nil {
		return fmt.Errorf("getting SensorLink manifest: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if jsonOutput {
		return writeLiteHardwareJSON(cmd.OutOrStdout(), hw)
	}
	writeLiteHardwareText(cmd.OutOrStdout(), hw)
	return nil
}

type liteHardwareJSON struct {
	DeviceInfo     liteDeviceInfoJSON `json:"device_info"`
	BuildInfo      *liteBuildInfoJSON `json:"build_info"`
	SensorManifest json.RawMessage    `json:"sensor_manifest"`
}

type liteDeviceInfoJSON struct {
	OS               string `json:"os"`
	OSVersion        string `json:"os_version"`
	CPUArchitecture  string `json:"cpu_architecture"`
	Target           string `json:"target"`
	Board            string `json:"board"`
	WasmAppSupport   bool   `json:"wasm_app_support"`
	NativeAppSupport bool   `json:"native_app_support"`
}

type liteBuildInfoJSON struct {
	OSVersion string `json:"os_version"`
	// BuildProfile is the profile's JSON object, or the device's string
	// when it is not one.
	BuildProfile any    `json:"build_profile"`
	BuildTool    string `json:"build_tool"`
}

func writeLiteHardwareJSON(w io.Writer, hw liteHardware) error {
	manifest, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(hw.manifest)
	if err != nil {
		return err
	}
	di := hw.deviceInfo
	out := liteHardwareJSON{
		DeviceInfo: liteDeviceInfoJSON{
			OS:               di.OS,
			OSVersion:        di.OSVersion,
			CPUArchitecture:  di.CPUArchitecture,
			Target:           di.Target,
			Board:            di.Board,
			WasmAppSupport:   di.WasmAppSupport,
			NativeAppSupport: di.NativeAppSupport,
		},
		SensorManifest: manifest,
	}
	if bi := hw.buildInfo; bi != nil {
		var profile any = bi.BuildProfile
		if isJSONObject(bi.BuildProfile) {
			profile = json.RawMessage(bi.BuildProfile)
		}
		out.BuildInfo = &liteBuildInfoJSON{OSVersion: bi.OSVersion, BuildProfile: profile, BuildTool: bi.BuildTool}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func isJSONObject(s string) bool {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(s))
}

const liteHardwareLabelWidth = 14

func writeLiteField(w io.Writer, indent, label, value string, width int) {
	label = tui.StripControl(label)
	value = tui.StripControl(value)
	fmt.Fprintf(w, "%s%s %s\n", indent, tui.Dim(fmt.Sprintf("%-*s", width, label+":")), tui.Value(value))
}

func notReportedIfEmpty(s string) string {
	if s == "" {
		return "not reported"
	}
	return s
}

func writeLiteHardwareText(w io.Writer, hw liteHardware) {
	di := hw.deviceInfo
	field := func(label, value string) { writeLiteField(w, "  ", label, value, liteHardwareLabelWidth) }

	fmt.Fprintln(w, tui.Header("Device"))
	field("OS", notReportedIfEmpty(strings.TrimSpace(di.OS+" "+di.OSVersion)))
	field("Architecture", notReportedIfEmpty(di.CPUArchitecture))
	field("Target", notReportedIfEmpty(di.Target))
	field("Board", notReportedIfEmpty(di.Board))
	field("WASM apps", yesNo(di.WasmAppSupport))
	field("Native apps", yesNo(di.NativeAppSupport))

	fmt.Fprintln(w)
	fmt.Fprintln(w, tui.Header("Build"))
	if bi := hw.buildInfo; bi == nil {
		fmt.Fprintf(w, "  %s\n", tui.Dim("not reported by this firmware"))
	} else {
		field("Version", notReportedIfEmpty(bi.OSVersion))
		field("Build tool", notReportedIfEmpty(bi.BuildTool))
		writeLiteBuildProfile(w, bi.BuildProfile)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, tui.Header("SensorLink channels"))
	sensors := hw.manifest.GetSensors()
	if len(sensors) == 0 {
		fmt.Fprintf(w, "  %s\n", tui.Dim("No SensorLink channels."))
		return
	}
	rows := make([][]string, 0, len(sensors))
	for _, ch := range sensors {
		kind, format := liteSensorFormat(ch)
		rows = append(rows, []string{
			fmt.Sprint(ch.GetChannelId()), fmt.Sprint(ch.GetInputId()), tui.StripControl(ch.GetName()),
			kind, tui.StripControl(format), tui.StripControl(liteSensorSource(ch.GetSource())),
		})
		// A composed sensor gets one row per field, drawn as a tree. Any
		// other schema, malformed composed ones included, has none.
		fields, _ := sensorlink.ParseComposedSchema(ch.GetSensor().GetSchema())
		for i, f := range fields {
			branch := "├─"
			if i == len(fields)-1 {
				branch = "└─"
			}
			rows = append(rows, []string{
				"", "", "  " + branch + " " + tui.StripControl(f.Name), "",
				tui.StripControl(f.Schema) + " " + liteComposedAddress(f), "",
			})
		}
	}
	fmt.Fprint(w, tui.RenderTable([]string{"ID", "Input", "Name", "Type", "Format", "Source"}, rows))
}

// writeLiteBuildProfile prints the profile's keys sorted, one per line, or
// the device's string when it is not a JSON object.
func writeLiteBuildProfile(w io.Writer, profile string) {
	values := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(profile))
	dec.UseNumber()
	if !isJSONObject(profile) || dec.Decode(&values) != nil {
		writeLiteField(w, "  ", "Profile", notReportedIfEmpty(profile), liteHardwareLabelWidth)
		return
	}
	if len(values) == 0 {
		writeLiteField(w, "  ", "Profile", "empty", liteHardwareLabelWidth)
		return
	}
	keys := make([]string, 0, len(values))
	width := 0
	for k := range values {
		keys = append(keys, k)
		width = max(width, utf8.RuneCountInString(tui.StripControl(k))+1)
	}
	sort.Strings(keys)
	fmt.Fprintf(w, "  %s\n", tui.Dim("Profile:"))
	for _, k := range keys {
		writeLiteField(w, "    ", k, liteProfileValue(values[k]), width)
	}
}

func liteProfileValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSpace(buf.String())
}

func liteSensorFormat(ch *sensorlinkpb.SensorDescriptor) (kind, format string) {
	switch {
	case ch.GetVideo() != nil:
		v := ch.GetVideo()
		format = fmt.Sprintf("%s %dx%d", v.GetCodec(), v.GetWidth(), v.GetHeight())
		if v.GetFps() != 0 {
			format += fmt.Sprintf(" @%dfps", v.GetFps())
		}
		return "video", format
	case ch.GetAudio() != nil:
		a := ch.GetAudio()
		return "audio", fmt.Sprintf("%s %d Hz, %d ch", a.GetCodec(), a.GetSampleRate(), a.GetChannels())
	case ch.GetSensor() != nil:
		s := ch.GetSensor()
		schema := s.GetSchema()
		// A composed schema's fields get rows of their own.
		if _, err := sensorlink.ParseComposedSchema(schema); err == nil {
			schema = ""
		}
		return "sensor", strings.TrimSpace(fmt.Sprintf("%s %d Hz, %d B/sample", schema, s.GetRateHz(), s.GetSampleBytes()))
	default:
		return "unknown", ""
	}
}

// liteComposedAddress writes a composed field's address as the schema does:
// "@index", or "@index.length" when the field has a length of its own.
func liteComposedAddress(f sensorlink.ComposedField) string {
	if f.Length == 0 {
		return fmt.Sprintf("@%d", f.Index)
	}
	return fmt.Sprintf("@%d.%d", f.Index, f.Length)
}

func liteSensorSource(src *sensorlinkpb.SensorSource) string {
	if src == nil {
		return ""
	}
	return fmt.Sprintf("%s ch %d", src.GetPairingKey(), src.GetChannelId())
}
