package main

import (
	"bytes"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/native/host"
	"testing"
	"unsafe"

	"github.com/wendylabsinc/wendy/go/fleet"
	"github.com/wendylabsinc/wendy/go/internal/native/backend"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	invite "github.com/wendylabsinc/wendy/go/proto/gen/cloudinvitepb"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/telemetry"
)

func cstring(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	var result []byte
	for i := 0; ; i++ {
		value := *(*byte)(unsafe.Add(p, i))
		if value == 0 {
			return string(result)
		}
		result = append(result, value)
	}
}

func TestTypedResultsAndDestructors(t *testing.T) {
	for i := 0; i < 100; i++ {
		d := devices([]discovery.Target{{ID: "device-1", Name: "Cámara", Transport: "Cloud", Selector: "cloud://fixture"}}, nil)
		if d.count != 1 || cstring(unsafe.Pointer(d.items.name)) != "Cámara" || d.items.transport != 2 {
			t.Fatal("device fields changed")
		}
		WDDevicesFree(d)
		a := apps([]*pb.AppContainer{{AppName: "fixture", HttpPort: 8080, RunningState: pb.AppRunningState_CRASH_LOOPING,
			Services: []*pb.ServiceEntry{{Name: "api", RunningState: pb.AppRunningState_RUNNING}}}}, nil)
		if a.count != 1 || a.items.http_port != 8080 || a.items.state != 2 || a.items.service_count != 1 || cstring(unsafe.Pointer(a.items.services.name)) != "api" {
			t.Fatal("nested app fields changed")
		}
		WDAppsFree(a)
		c := cameras([]*pb.VideoDevice{{Id: 0, Name: "Camera zero", Path: "/dev/video0", StableId: "sensorlink:test:0"}}, nil)
		if c.count != 1 || c.items.id != 0 || cstring(unsafe.Pointer(c.items.stable_id)) != "sensorlink:test:0" || cstring(unsafe.Pointer(c.items.path)) != "/dev/video0" {
			t.Fatal("camera zero lost")
		}
		WDCamerasFree(c)
		recovery := statusResult(&backend.IdentityRecoveryError{Err: errors.New("identity changed")})
		if recovery.can_forget_identity != 1 || cstring(unsafe.Pointer(recovery.message)) != "identity changed" {
			t.Fatal("missing recovery")
		}
		WDStatusFree(recovery)
	}
	WDDevicesFree(devices(nil, nil))
	WDAppsFree(apps(nil, nil))
	WDCamerasFree(cameras(nil, nil))
	WDStatusFree(statusResult(nil))
	WDDevicesFree(nil)
	WDAppsFree(nil)
	WDCamerasFree(nil)
	WDStatusFree(nil)
	WDConnectionFree(nil)
	WDVPNFree(nil)
	WDEventsFree(nil)
}

func TestRawEventBuffersAndStructuredLogs(t *testing.T) {
	raw := []byte{0, 255, 0, 1, 128}
	batch := events([]backend.Event{
		{Kind: backend.EventVideo, Session: 42, Stream: 123, Bytes: raw},
		{Kind: backend.EventLog, Session: 42, Stream: 124, Log: &backend.LogRecord{
			Timestamp: 1234567890123456789, Level: backend.LogError, Body: "first\n  frame", App: "fixture", Service: "api",
		}},
	})
	defer WDEventsFree(batch)
	items := unsafe.Slice(batch.items, int(batch.count))
	if items[0].kind != 6 || items[0].session != 42 || items[0].stream != 123 {
		t.Fatal("video envelope changed")
	}
	raw[1] = 0 // C memory owns a copy, not a pointer into the Go slice.
	if !bytes.Equal(unsafe.Slice((*byte)(unsafe.Pointer(items[0].bytes)), int(items[0].byte_count)), []byte{0, 255, 0, 1, 128}) {
		t.Fatal("raw byte ownership changed")
	}
	if items[1].log.timestamp_ns != 1234567890123456789 || items[1].log.level != 5 || cstring(unsafe.Pointer(items[1].log.body)) != "first\n  frame" {
		t.Fatal("structured log changed")
	}
	WDEventsFree(events(nil))
}

func TestTypedEntryPointsRejectInvalidState(t *testing.T) {
	apps := WDApps()
	if apps.status.message == nil || apps.count != 0 {
		t.Fatal("apps without connection succeeded")
	}
	WDAppsFree(apps)
	vpn := WDStartVPN(nil, 0, nil)
	if vpn.status.message == nil {
		t.Fatal("empty routes accepted")
	}
	WDVPNFree(vpn)
	connection := WDForgetIdentityAndReconnect(nil, WDBeginConnection(), 0)
	if connection.status.message == nil {
		t.Fatal("unpin without refusal accepted")
	}
	WDConnectionFree(connection)
	status := WDStartCamera(0, 1, 123, nil)
	if status.message == nil {
		t.Fatal("camera without connection accepted")
	}
	WDStatusFree(status)
	WDEventsFree(WDPollEvents())
}

func TestResourceResultOwnsNestedValues(t *testing.T) {
	temp := 0.0
	seconds := int64(120)
	snapshot := &telemetry.Snapshot{Host: &pb.HostStats{CpuCount: 4, MemTotalBytes: 4096, MemAvailableBytes: 1024, Gpus: []*pb.GpuStats{{Name: "GPU", TempC: &temp}}, ThermalZones: []*pb.ThermalZone{{Name: "CPU", TempC: 45}}, Battery: &pb.BatteryStats{Percent: 50, State: pb.BatteryState_BATTERY_STATE_CHARGING, SecondsRemaining: &seconds}}, Storage: &pb.DiskPartition{Mountpoint: "/data", UsedBytes: 1024, TotalBytes: 8192}, CPUPercent: 25, HasCPU: true, Rows: []telemetry.ResourceRow{{ID: "app/api", App: "app", Name: "api", IsService: true, HasCPU: true, CPUPercent: 12, State: pb.AppRunningState_RUNNING}}}
	for i := 0; i < 100; i++ {
		result := resourceResult(snapshot, nil)
		if result.cpu.available != 1 || result.cpu.value != 25 || result.memory_used != 3072 || result.battery.has_estimate != 1 || result.battery.seconds_remaining != 120 {
			t.Fatal("host fields lost")
		}
		if result.gpus.temperature.available != 1 || result.gpus.power.available != 0 || cstring(unsafe.Pointer(result.gpus.name)) != "GPU" {
			t.Fatal("GPU presence lost")
		}
		if result.rows.is_service != 1 || cstring(unsafe.Pointer(result.rows.id)) != "app/api" || cstring(unsafe.Pointer(result.disk_mount)) != "/data" {
			t.Fatal("nested fields lost")
		}
		WDResourcesFree(result)
	}
	WDResourcesFree(resourceResult(nil, errors.New("fixture")))
	WDResourcesFree(nil)
	WDPortsFree(nil)
}

func TestOrganizationResultOwnsNestedValues(t *testing.T) {
	snapshot := cloudFixture()
	for i := 0; i < 100; i++ {
		result := organizationResult(snapshot, nil)
		if result.member_count != 1 || result.role_count != 1 || result.access_count != 1 || result.invite_count != 1 {
			t.Fatal("missing organization data")
		}
		if got := cstring(unsafe.Pointer(unsafe.Slice(result.members, 1)[0].email)); got != "person@example.com" {
			t.Fatal(got)
		}
		if got := cstring(unsafe.Pointer(unsafe.Slice(unsafe.Slice(result.roles, 1)[0].permissions, 1)[0])); got != "device:read" {
			t.Fatal(got)
		}
		WDOrganizationFree(result)
	}
	WDOrganizationFree(organizationResult(nil, errors.New("denied")))
	WDOrganizationFree(nil)
}

func cloudFixture() *fleet.Organization {
	return &fleet.Organization{
		Organization: &cloudpb.Organization{Name: "Example"},
		Members:      []fleet.CloudMember{{Member: &cloudpb.OrganizationMember{UserId: "user", RoleId: "role"}, Email: "person@example.com"}},
		Roles:        []*cloudpb.Role{{Id: "role", Permissions: []string{"device:read"}}},
		Devices:      []*cloudpb.Asset{{Id: "device", Name: "Camera"}},
		Access:       []*cloudpb.AccessEntry{{Id: "entry", PrincipalId: "user", Effect: cloudpb.AccessEffect_ACCESS_EFFECT_DENY}},
		Invites:      []*invite.OrganizationInvite{{Id: "invite", Role: "viewer"}},
		Permissions:  []string{"member:add"},
	}
}

func TestLiteDeviceAndJPEGBridgeOwnership(t *testing.T) {
	devicesResult := devices([]discovery.Target{{ID: "lite", Lite: true, Transport: "USB"}}, nil)
	defer WDDevicesFree(devicesResult)
	if devicesResult.items.lite != 1 || devicesResult.items.transport != 3 {
		t.Fatal("lost Lite transport metadata")
	}
	raw := []byte{0xff, 0xd8, 0xff, 0xd9}
	batch := events([]backend.Event{{Kind: backend.EventJPEG, Session: 8, Stream: 9, Bytes: raw}})
	defer WDEventsFree(batch)
	raw[0] = 0
	if batch.items.kind != 8 || batch.items.session != 8 || batch.items.stream != 9 ||
		!bytes.Equal(unsafe.Slice((*byte)(unsafe.Pointer(batch.items.bytes)), int(batch.items.byte_count)), []byte{0xff, 0xd8, 0xff, 0xd9}) {
		t.Fatal("JPEG event did not own its bytes or preserve routing")
	}
}

func TestFailureMetadataSurvivesStatusAndEvents(t *testing.T) {
	cause := failure.Wrap(errors.New("diagnostic text can change"), failure.CredentialsExpired, failure.SignIn)
	result := statusResult(cause)
	defer WDStatusFree(result)
	if int32(result.error_code) != int32(failure.CredentialsExpired) || int32(result.remedy) != int32(failure.SignIn) || result.can_forget_identity != 0 {
		t.Fatal("status lost metadata or offered trust reset")
	}
	batch := events([]backend.Event{{Kind: backend.EventLoginError, Err: cause}})
	defer WDEventsFree(batch)
	if int32(batch.items.error_code) != int32(failure.CredentialsExpired) || int32(batch.items.remedy) != int32(failure.SignIn) || cstring(unsafe.Pointer(batch.items.text)) != cause.Error() {
		t.Fatal("event lost metadata or diagnostics")
	}
}

func TestCameraROSIdentitySurvivesBridge(t *testing.T) {
	input := []*pb.VideoDevice{
		{Id: 128, Name: "Renamed sensor", Transport: pb.VideoTransport_VIDEO_TRANSPORT_ROS2, Topic: "/thermal/exact/temperature", StableId: "ros2:identity"},
		{Id: 2, Name: "ROS 2 misleading name", Topic: "/thermal/exact/temperature"},
	}
	result := cameras(input, nil)
	defer WDCamerasFree(result)
	rows := unsafe.Slice(result.items, int(result.count))
	if rows[0].ros2 != 1 || cstring(unsafe.Pointer(rows[0].topic)) != input[0].Topic || cstring(unsafe.Pointer(rows[0].stable_id)) != input[0].StableId {
		t.Fatal("ROS transport and topic identity lost across bridge")
	}
	if rows[1].ros2 != 0 {
		t.Fatal("camera name inferred a ROS transport")
	}
}

func TestNativeEventReaderCancellation(t *testing.T) {
	original := desktop
	desktop = backend.New(host.Services{})
	defer func() { desktop = original }()
	reader := WDEventReaderCreate()
	preview := WDPreviewCreate()
	if reader == 0 || preview == 0 {
		t.Fatal("failed to create native readers")
	}
	WDEventReaderCancel(reader)
	WDPreviewClose(preview)
	if WDEventReaderWait(reader) != 0 {
		t.Fatal("retired reader reported readiness")
	}
	host := WDEventReaderRead(reader)
	defer WDEventsFree(host)
	next := WDEventReaderNext(reader)
	defer WDEventsFree(next)
	stream := WDPreviewWait(preview)
	defer WDEventsFree(stream)
	if host == nil || stream == nil || next == nil || host.count != 0 || stream.count != 0 || next.count != 0 {
		t.Fatal("terminal batches must be owned, empty results")
	}
}
