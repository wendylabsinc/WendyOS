package data

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func cameraStoreCampaign(capture string) []byte {
	return minimalCampaign(1, "camera: front\n    capture: {"+capture+"}", "wifi")
}

func TestCaptureStoreParsesFromYAML(t *testing.T) {
	for capture, want := range map[string]string{
		"rate: 5":       "",
		"store: video":  CaptureStoreVideo,
		"store: frames": CaptureStoreFrames,
		"store: both":   CaptureStoreBoth,
	} {
		campaign, err := ParseCampaign(cameraStoreCampaign(capture))
		if err != nil {
			t.Errorf("capture {%s} was rejected: %v", capture, err)
			continue
		}
		if got := campaign.Sources[0].Capture.Store; got != want {
			t.Errorf("capture {%s} parsed store %q, want %q", capture, got, want)
		}
	}
}

func TestCaptureStoreParsesFromJSON(t *testing.T) {
	for raw, want := range map[string]string{
		`{"mode":"continuous"}`: "",
		`{"store":"video"}`:     CaptureStoreVideo,
		`{"store":"frames"}`:    CaptureStoreFrames,
		`{"store":"both"}`:      CaptureStoreBoth,
	} {
		var capture SourceCapture
		if err := json.Unmarshal([]byte(raw), &capture); err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if capture.Store != want {
			t.Errorf("%s parsed store %q, want %q", raw, capture.Store, want)
		}
		if err := validateSourceCapture(CampaignSource{Camera: "front", Capture: &capture}); err != nil {
			t.Errorf("%s was rejected: %v", raw, err)
		}
	}
	plan := `{"version":1,"name":"json-plan","sources":[{"camera":"front","capture":{"store":"both"}}],` +
		`"capture":{"buffer":"1s","after_trigger":"1s","triggers":[{"event":"go"}]},"upload":{"when":"wifi"},"export":{"annotation":"cvat"}}`
	campaign, err := ParseCampaign([]byte(plan))
	if err != nil {
		t.Fatalf("a JSON plan with store was rejected: %v", err)
	}
	if got := campaign.Sources[0].Capture.Store; got != CaptureStoreBoth {
		t.Fatalf("a JSON plan parsed store %q, want %q", got, CaptureStoreBoth)
	}
}

func TestCaptureStoreRejectsUnknownValue(t *testing.T) {
	_, err := ParseCampaign(cameraStoreCampaign("store: stills"))
	if err == nil {
		t.Fatal("an unknown store value was accepted")
	}
	if want := "sources[0].capture: store must be one of video, frames, both, detections"; err.Error() != want {
		t.Fatalf("error %q, want %q", err, want)
	}
}

func TestCaptureStoreRejectedOnNonCameraSources(t *testing.T) {
	for name, source := range map[string]string{
		"audio":     "audio: C920\n    capture: {store: frames}",
		"telemetry": "telemetry: true\n    capture: {store: video}",
	} {
		_, err := ParseCampaign(minimalCampaign(1, source, "wifi"))
		if err == nil {
			t.Errorf("store on a %s source was accepted", name)
			continue
		}
		if want := "sources[0].capture: store applies only to camera and sensor sources"; err.Error() != want {
			t.Errorf("%s: error %q, want %q", name, err, want)
		}
	}
}

func sensorStoreCampaign(capture string) []byte {
	source := "ros2: sensorlink:domain-0:/sensorlink/porch/thermal"
	if capture != "" {
		source += "\n    capture: {" + capture + "}"
	}
	return minimalCampaign(1, source, "wifi")
}

// A sensor's readings are recorded as they are unless its source asks for a
// picture of them.
func TestSensorStoreDefaultsToDataAndAcceptsPictureAndBoth(t *testing.T) {
	for capture, want := range map[string]struct{ data, picture bool }{
		"":               {data: true},
		"store: data":    {data: true},
		"store: picture": {picture: true},
		"store: both":    {data: true, picture: true},
	} {
		campaign, err := ParseCampaign(sensorStoreCampaign(capture))
		if err != nil {
			t.Errorf("%q was rejected: %v", capture, err)
			continue
		}
		got := campaign.Sources[0].Capture
		if got.StoresData() != want.data || got.StoresPicture() != want.picture {
			t.Errorf("%q stores data=%v picture=%v, want data=%v picture=%v", capture, got.StoresData(), got.StoresPicture(), want.data, want.picture)
		}
	}
}

func TestSensorStoreRejectsCameraValuesAndCamerasRejectSensorValues(t *testing.T) {
	for _, store := range []string{CaptureStoreVideo, CaptureStoreFrames} {
		_, err := ParseCampaign(sensorStoreCampaign("store: " + store))
		if want := "sources[0].capture: store on a sensor source must be one of data, picture, both; video and frames apply only to camera sources"; err == nil || err.Error() != want {
			t.Errorf("store: %s on a sensor source: error %v, want %q", store, err, want)
		}
	}
	for _, store := range []string{CaptureStoreData, CaptureStorePicture} {
		_, err := ParseCampaign(cameraStoreCampaign("store: " + store))
		if want := "sources[0].capture: store: " + store + " applies only to sensor sources; a camera stores one of video, frames, both, detections"; err == nil || err.Error() != want {
			t.Errorf("store: %s on a camera: error %v, want %q", store, err, want)
		}
	}
	// A camera's own values mean what they meant.
	for store, want := range map[string]struct{ video, frames bool }{"": {video: true}, "store: video": {video: true}, "store: frames": {frames: true}, "store: both": {video: true, frames: true}} {
		campaign, err := ParseCampaign(cameraStoreCampaign(store))
		if err != nil {
			t.Fatalf("camera %q was rejected: %v", store, err)
		}
		if got := campaign.Sources[0].Capture; got.StoresVideo() != want.video || got.StoresFrames() != want.frames {
			t.Errorf("camera %q stores video=%v frames=%v", store, got.StoresVideo(), got.StoresFrames())
		}
	}
}

func TestCaptureStoreRejectedInSnapshotMode(t *testing.T) {
	for _, store := range []string{CaptureStoreVideo, CaptureStoreFrames, CaptureStoreBoth} {
		_, err := ParseCampaign(cameraStoreCampaign("mode: snapshot, interval: 2s, store: " + store))
		if err == nil {
			t.Errorf("store: %s was accepted in snapshot mode", store)
			continue
		}
		if want := "sources[0].capture: store applies only to continuous capture; snapshot mode always stores single frames"; err.Error() != want {
			t.Errorf("store: %s: error %q, want %q", store, err, want)
		}
	}
	if _, err := ParseCampaign(cameraStoreCampaign("mode: snapshot, interval: 2s")); err != nil {
		t.Fatalf("snapshot mode without store was rejected: %v", err)
	}
}

// A camera mode the adapter does not implement yet deploys with the existing
// not-implemented warning and records continuously, so store is accepted with
// those modes rather than rejected.
func TestCaptureStoreFollowsTheCaptureModeDeploymentRule(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pendingModeWarnings := func(capture string) []string {
		t.Helper()
		campaign, err := manager.DeployCampaign(cameraStoreCampaign(capture))
		if err != nil {
			t.Fatalf("capture {%s} did not deploy: %v", capture, err)
		}
		var warnings []string
		for _, warning := range campaign.Warnings {
			if strings.Contains(warning, "not implemented yet") {
				warnings = append(warnings, warning)
			}
		}
		return warnings
	}
	for _, capture := range []string{
		"store: frames",
		"mode: continuous, rate: 5, store: both",
	} {
		if warnings := pendingModeWarnings(capture); len(warnings) != 0 {
			t.Errorf("capture {%s} warned although the camera adapter implements its mode: %v", capture, warnings)
		}
	}
	for _, capture := range []string{
		"mode: fragment, pre: 1s, store: frames",
		`mode: threshold, trigger: "model.uncertainty > 0.9", store: both`,
	} {
		warnings := pendingModeWarnings(capture)
		if len(warnings) != 1 || !strings.Contains(warnings[0], "camera:front") {
			t.Errorf("capture {%s} must deploy with the not-implemented mode warning: %v", capture, warnings)
		}
	}
}

func TestCaptureStoreAccessors(t *testing.T) {
	var absent *SourceCapture
	for name, tc := range map[string]struct {
		capture       *SourceCapture
		video, frames bool
	}{
		"nil":    {absent, true, false},
		"empty":  {&SourceCapture{}, true, false},
		"video":  {&SourceCapture{Store: CaptureStoreVideo}, true, false},
		"frames": {&SourceCapture{Store: CaptureStoreFrames}, false, true},
		"both":   {&SourceCapture{Store: CaptureStoreBoth}, true, true},
	} {
		if got := tc.capture.StoresVideo(); got != tc.video {
			t.Errorf("%s: StoresVideo() = %v, want %v", name, got, tc.video)
		}
		if got := tc.capture.StoresFrames(); got != tc.frames {
			t.Errorf("%s: StoresFrames() = %v, want %v", name, got, tc.frames)
		}
	}
}

func TestCaptureStoreSurvivesDeployAndResolution(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager.SetSourceProvider(func(context.Context) []Source {
		return []Source{{ID: "v4l2:/dev/video2", Kind: "camera", ClockDomain: "V4L2", Healthy: true, Detail: "Logitech Brio"}}
	})
	deployed, err := manager.DeployCampaign(cameraStoreCampaign("max_resolution: 1280x720, store: both"))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := manager.Campaign(deployed.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Sources[0].Capture.Store; got != CaptureStoreBoth {
		t.Fatalf("the stored plan holds store %q, want %q", got, CaptureStoreBoth)
	}
	_, _, captures, err := manager.ResolveCampaignSources(stored)
	if err != nil {
		t.Fatal(err)
	}
	if capture := captures["v4l2:/dev/video2"]; !capture.StoresVideo() || !capture.StoresFrames() {
		t.Fatalf("the resolved capture policy lost store: %+v", capture)
	}
	cameras, err := manager.ResolveCampaignCameraSources(stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(cameras) != 1 || !cameras[0].Capture.StoresFrames() {
		t.Fatalf("the resolved camera source lost store: %+v", cameras)
	}

	planJSON, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(planJSON), `"store":"both"`) {
		t.Fatalf("the plan JSON shown for a deployed campaign omits store: %s", planJSON)
	}
	planYAML, err := yaml.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := ParseCampaign(planYAML)
	if err != nil {
		t.Fatalf("the re-marshalled plan no longer parses: %v\n%s", err, planYAML)
	}
	if got := reparsed.Sources[0].Capture.Store; got != CaptureStoreBoth {
		t.Fatalf("the re-marshalled plan holds store %q, want %q", got, CaptureStoreBoth)
	}
	if reparsed.Revision != deployed.Revision {
		t.Fatalf("the re-marshalled plan hashed to %s, want %s", reparsed.Revision, deployed.Revision)
	}
}

func TestCaptureStoreOmittedWhenUnset(t *testing.T) {
	campaign, err := ParseCampaign(cameraStoreCampaign("rate: 5"))
	if err != nil {
		t.Fatal(err)
	}
	planJSON, err := json.Marshal(campaign)
	if err != nil {
		t.Fatal(err)
	}
	planYAML, err := yaml.Marshal(campaign)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(planJSON), "store") || strings.Contains(string(planYAML), "store") {
		t.Fatalf("a plan without store serialises the key, which an older agent rejects:\n%s\n%s", planJSON, planYAML)
	}
}

// captureBlockDigestPinRevision is the revision this plan had before store
// existed. Deployed campaigns that never name store must keep their revision.
const captureBlockDigestPinRevision = "8b89be298fb29d0105eb01b66046518d5c7e2677cc24dd54feac43ed67124a7e"

func TestCaptureStoreChangesTheRevisionOnlyWhenDeclared(t *testing.T) {
	const capture = "mode: snapshot, interval: 2s, max_resolution: 1280x720"
	revision := func(capture string) string {
		t.Helper()
		campaign, err := ParseCampaign(cameraStoreCampaign(capture))
		if err != nil {
			t.Fatal(err)
		}
		return campaign.Revision
	}
	if got := revision(capture); got != captureBlockDigestPinRevision {
		t.Fatalf("a plan without store now hashes to %s, want the pinned %s", got, captureBlockDigestPinRevision)
	}
	const continuous = "max_resolution: 1280x720"
	unset, frames, both := revision(continuous), revision(continuous+", store: frames"), revision(continuous+", store: both")
	if frames == unset || both == unset || frames == both {
		t.Fatalf("store did not reach the revision: unset=%s frames=%s both=%s", unset, frames, both)
	}
}

func TestDeployWarnsWhenACameraSelectorIsListedTwice(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repeatedSelectorWarnings := func(sources string) []string {
		t.Helper()
		campaign, err := manager.DeployCampaign(minimalCampaign(1, sources, "wifi"))
		if err != nil {
			t.Fatal(err)
		}
		var warnings []string
		for _, warning := range campaign.Warnings {
			if strings.Contains(warning, "listed more than once") {
				warnings = append(warnings, warning)
			}
		}
		return warnings
	}
	warnings := repeatedSelectorWarnings("camera: front\n    capture: {store: video}\n  - camera: \" front \"\n    capture: {store: frames}\n  - camera: side")
	if len(warnings) != 1 {
		t.Fatalf("a camera listed twice must warn once: %v", warnings)
	}
	for _, want := range []string{"camera:front", "last capture block", "store: detections", "store: both"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning %q does not name %q", warnings[0], want)
		}
	}
	if strings.Contains(warnings[0], "camera:side") {
		t.Errorf("warning names a camera listed once: %q", warnings[0])
	}
	if warnings := repeatedSelectorWarnings("camera: front\n  - camera: side\n  - telemetry: true"); len(warnings) != 0 {
		t.Fatalf("distinct cameras warned: %v", warnings)
	}
}

func TestDetectionsOnlySkipsPreRollDiscovery(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetSourceProvider(func(context.Context) []Source {
		t.Fatal("a detections-only plan needs no recording inventory to release the old buffer")
		return nil
	})
	c := Campaign{Sources: []CampaignSource{
		{Camera: "*", Capture: &SourceCapture{Store: CaptureStoreDetections}},
		{ROS2: "/scan"},
	}}
	if armed, err := m.ResolveCampaignCameraSources(c); err != nil || len(armed) != 0 {
		t.Fatalf("pre-roll cameras: %v, %v", armed, err)
	}
}

func TestCampaignDetectionStore(t *testing.T) {
	const model = `inference:
  model: test/people
  revision: "0123456789abcdef0123456789abcdef01234567"
  labels: [person]
  threshold: 0.5
  rate: 2
  event: go
  clear_after: 5s
  cooldown: 30s
`
	for _, bad := range []string{
		string(cameraStoreCampaign("store: detections")),
		string(cameraStoreCampaign("store: detections")) + model + "  enabled: false\n",
		string(cameraStoreCampaign("store: detections")) + model + "  task: image-classification\n",
		string(cameraStoreCampaign("store: detections, preset: fast")) + model,
		string(cameraStoreCampaign("store: detections, rate: 2")) + model,
		string(cameraStoreCampaign("mode: snapshot, interval: 1s, store: detections")) + model,
		string(minimalCampaign(1, "ros2: /temp\n    capture: {store: detections}", "manual")) + model,
	} {
		if _, err := ParseCampaign([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const camera = "v4l2:/dev/video97"
	const other = "v4l2:/dev/video96"
	m.SetSourceProvider(func(context.Context) []Source {
		return []Source{{ID: camera, Kind: "camera", Healthy: true}, {ID: other, Kind: "camera", Healthy: true}}
	})
	const detection = "camera: " + camera + "\n    capture: {mode: continuous, store: detections}"
	const wildcard = "camera: \"*\"\n    capture: {store: both}"
	// A broad selector must never override an explicit restriction, even
	// with an armed camera buffer and in either declaration order.
	for _, source := range []string{detection, detection + "\n  - " + wildcard, wildcard + "\n  - " + detection} {
		raw := string(minimalCampaign(1, source, "manual")) + model
		c, err := m.DeployCampaign([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		saved, err := m.Campaign(c.Name)
		if err != nil {
			t.Fatal(err)
		}
		input, _, policy, err := m.ResolveCampaignSources(saved)
		if err != nil || !policy[camera].DetectionsOnly() || policy[camera].StoresVideo() || policy[camera].StoresFrames() || !strings.Contains(strings.Join(input, ","), camera) {
			t.Fatalf("inference inputs %v, %v, %v", input, policy, err)
		}
		media, _, _, _, err := m.ResolveCampaignSourcesDegrading(t.Context(), saved)
		if err != nil {
			t.Fatal(err)
		}
		armed, err := m.ResolveCampaignCameraSources(saved)
		if err != nil {
			t.Fatal(err)
		}
		if source == detection {
			if len(armed) != 0 || len(media) != 1 || media[0] != "applications" {
				t.Fatalf("recording %v, pre-roll %v", media, armed)
			}
		} else if len(armed) != 1 || armed[0].ID != other || len(media) != 2 || media[0] != "applications" || media[1] != other {
			t.Fatalf("overlap recorded %v, pre-roll %v", media, armed)
		}
	}
}
