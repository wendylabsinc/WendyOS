package data

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/datadoc"
	"gopkg.in/yaml.v3"
)

const CampaignVersion = 1

// ErrInvalidCampaignName marks a syntactically invalid campaign name so RPC
// handlers can return InvalidArgument rather than NotFound.
var ErrInvalidCampaignName = errors.New("invalid campaign name")

// SourceCapture is an optional per-source capture policy. The camera adapter
// implements the "continuous" (default) and "snapshot" modes; other
// combinations are validated so authored plans are portable, and deployment
// reports them as not yet implemented rather than silently recording
// continuously.
//
// Snapshot stills and the continuous-mode rate cap additionally require a
// camera that delivers whole frames, which today means a local V4L2 camera
// the agent captures natively: one with H.264 output, whose stills are key
// frames, or a webcam that offers JPEG, whose stills are its JPEG frames and
// whose video is made one access unit per JPEG frame. IP cameras and
// GStreamer-encoded pipelines (CSI sensors, USB cameras with neither) deliver
// byte-stream chunks that cannot be cut into standalone files without
// corruption, so those sources record continuously at the stream rate and the
// episode manifest's source detail records that the policy was not applied.
// Store (frames, both) likewise needs a camera with whole frames of its own;
// one without records video and says so.
// Which case applies is only knowable once the stream is running, so this is
// reported per episode rather than warned at deployment.
type SourceCapture struct {
	// Mode is one of continuous (default), snapshot, fragment, or threshold.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// Interval is the snapshot period (snapshot mode only).
	Interval string `json:"interval,omitempty" yaml:"interval,omitempty"`
	// Rate caps the capture rate in hertz (continuous mode only).
	Rate float64 `json:"rate,omitempty" yaml:"rate,omitempty"`
	// Pre and Post bound a fragment around an occurrence (fragment mode only).
	Pre  string `json:"pre,omitempty" yaml:"pre,omitempty"`
	Post string `json:"post,omitempty" yaml:"post,omitempty"`
	// Trigger is a field threshold expression such as "model.uncertainty > 0.9"
	// or "level_db > -20" (threshold mode only). The 0..1 range applies only to
	// model.uncertainty; other fields carry their own units.
	Trigger string `json:"trigger,omitempty" yaml:"trigger,omitempty"`
	// Fragment is the captured duration per threshold crossing (threshold mode only).
	Fragment string `json:"fragment,omitempty" yaml:"fragment,omitempty"`
	// MaxResolution caps camera capture as WxH, for example 1280x720 (camera sources only).
	MaxResolution string `json:"max_resolution,omitempty" yaml:"max_resolution,omitempty"`
	// Store is what the episode keeps of a source's continuous recording. Of a
	// camera: video (default), frames, both, or detections. Of a sensor
	// (a ros2 source): data (default, its readings as they are), picture (a
	// video rendered from them, instead), or both.
	Store string `json:"store,omitempty" yaml:"store,omitempty"`
	// Preset is how fast the software encoder works for the video this source
	// stores, one of appconfig.EncodePresets (camera sources that store
	// video, not snapshot mode). The camera's one encoder runs at the fastest
	// preset any consumer of its video states.
	Preset string `json:"preset,omitempty" yaml:"preset,omitempty"`
}

const (
	CaptureStoreDetections = "detections"
	CaptureStoreVideo      = "video"
	CaptureStoreFrames     = "frames"
	CaptureStoreBoth       = "both"
)

// What a sensor source's episode keeps: its readings as they are, a picture
// rendered from them, or (CaptureStoreBoth) the two.
const (
	CaptureStoreData    = "data"
	CaptureStorePicture = "picture"
)

var validCaptureStores = []string{CaptureStoreVideo, CaptureStoreFrames, CaptureStoreBoth, CaptureStoreDetections}

var validSensorCaptureStores = []string{CaptureStoreData, CaptureStorePicture, CaptureStoreBoth}

// StoresData reports whether a sensor source's readings are kept as they are.
func (sc *SourceCapture) StoresData() bool {
	return sc == nil || sc.Store != CaptureStorePicture
}

// StoresPicture reports whether a sensor source's readings are also rendered
// and kept as video. Nothing is rendered unless a source asks.
func (sc *SourceCapture) StoresPicture() bool {
	return sc != nil && (sc.Store == CaptureStorePicture || sc.Store == CaptureStoreBoth)
}

// DetectionsOnly keeps the model's predictions in application records.
// The camera supplies inference, never the episode recorder.
func (sc *SourceCapture) DetectionsOnly() bool {
	return sc != nil && sc.Store == CaptureStoreDetections
}

func (sc *SourceCapture) StoresVideo() bool {
	return sc == nil || (sc.Store != CaptureStoreFrames && !sc.DetectionsOnly())
}

func (sc *SourceCapture) StoresFrames() bool {
	return sc != nil && (sc.Store == CaptureStoreFrames || sc.Store == CaptureStoreBoth)
}

func (sc *SourceCapture) EncodePreset() appconfig.EncodePreset {
	if sc == nil {
		return appconfig.EncodePresetUnset
	}
	return appconfig.ParseEncodePreset(sc.Preset)
}

// EffectiveMode returns the declared capture mode, defaulting to continuous.
func (sc *SourceCapture) EffectiveMode() string {
	if sc == nil || sc.Mode == "" {
		return "continuous"
	}
	return sc.Mode
}

// IntervalDuration returns the validated snapshot interval, or zero when the
// policy declares none.
func (sc *SourceCapture) IntervalDuration() time.Duration {
	if sc == nil || sc.Interval == "" {
		return 0
	}
	d, err := time.ParseDuration(sc.Interval)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// MaxResolutionPixels returns the validated WxH resolution cap.
func (sc *SourceCapture) MaxResolutionPixels() (uint32, uint32, bool) {
	if sc == nil || sc.MaxResolution == "" {
		return 0, 0, false
	}
	width, height, found := strings.Cut(sc.MaxResolution, "x")
	w, errW := strconv.Atoi(width)
	h, errH := strconv.Atoi(height)
	if !found || errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return uint32(w), uint32(h), true
}

type CampaignSource struct {
	Camera      string         `json:"camera,omitempty" yaml:"camera,omitempty"`
	Audio       string         `json:"audio,omitempty" yaml:"audio,omitempty"`
	ROS2        string         `json:"ros2,omitempty" yaml:"ros2,omitempty"`
	Telemetry   bool           `json:"telemetry,omitempty" yaml:"telemetry,omitempty"`
	Calibration string         `json:"calibration_revision,omitempty" yaml:"calibration_revision,omitempty"`
	Capture     *SourceCapture `json:"capture,omitempty" yaml:"capture,omitempty"`
}

func (s CampaignSource) describe() string {
	switch {
	case s.Camera != "":
		return "camera:" + s.Camera
	case s.Audio != "":
		return "audio:" + s.Audio
	case s.ROS2 != "":
		return "ros2:" + s.ROS2
	case s.Telemetry:
		return "telemetry"
	}
	return "unknown"
}

func (s CampaignSource) kind() string {
	switch {
	case s.Camera != "":
		return "camera"
	case s.Audio != "":
		return "audio"
	case s.ROS2 != "":
		return "ros2"
	case s.Telemetry:
		return "telemetry"
	}
	return "unknown"
}

type CampaignTrigger struct {
	Event            string `json:"event,omitempty" yaml:"event,omitempty"`
	ModelUncertainty string `json:"model_uncertainty,omitempty" yaml:"model.uncertainty,omitempty"`
}

// CaptureModeContinuous starts a new episode whenever the previous one seals.
const CaptureModeContinuous = "continuous"

type CampaignCapture struct {
	Mode   string `json:"mode,omitempty" yaml:"mode,omitempty"`
	Buffer string `json:"buffer" yaml:"buffer"`
	// Drain holds the episode open for late application records after its adapters stop.
	Drain        string            `json:"drain,omitempty" yaml:"drain,omitempty"`
	AfterTrigger string            `json:"after_trigger" yaml:"after_trigger"`
	Triggers     []CampaignTrigger `json:"triggers,omitempty" yaml:"triggers,omitempty"`
}

type CampaignUpload struct {
	// When is one of always, wifi, or manual.
	When string `json:"when" yaml:"when"`
	// Destination names where this campaign's episodes upload. EMPTY (the
	// default) means they do NOT upload: they stay on the device, so a campaign
	// never sends data to the cloud without asking. `wendy` (or `default`)
	// uploads to the production Wendy Data Platform; any other value is a host or
	// host:port of a staging or self-hosted platform (any URL scheme and path are
	// stripped). It is never a credential or a bucket layout: the device's tenant
	// and bucket are resolved from its certificate identity, so a plan carries no
	// storage secret even when it names where episodes go.
	Destination string `json:"destination,omitempty" yaml:"destination,omitempty"`
	// MaxRate caps upload bandwidth in bytes per second. Plain integers and
	// human-readable rates such as "5MB/s" are accepted.
	MaxRate string `json:"max_rate,omitempty" yaml:"max_rate,omitempty"`
}

type CampaignRetention struct {
	// LocalQuota bounds on-device episode storage in bytes. Plain integers and
	// human-readable sizes such as "10GiB" are accepted.
	LocalQuota string `json:"local_quota,omitempty" yaml:"local_quota,omitempty"`
}

type CampaignExport struct {
	Annotation string `json:"annotation" yaml:"annotation"`
}

type CampaignPrivacy struct {
	Name     string `json:"name" yaml:"name"`
	Revision string `json:"revision,omitempty" yaml:"revision,omitempty"`
}

// NotifyOnEpisodeCommitted carries notification intent to cloud ingestion.
const NotifyOnEpisodeCommitted = "episode_committed"

// NotifyOnDetection sends an immediate agent-originated notification.
const NotifyOnDetection = "detection"

// NotifyOnEvent sends a notification when a named event is emitted.
const NotifyOnEvent = "event"

// ErrUnsupportedNotifyOn marks a notify.on value this schema version does not
// support, so callers can identify the rejection with errors.Is.
var ErrUnsupportedNotifyOn = errors.New("notify.on must be " + NotifyOnEpisodeCommitted + ", " + NotifyOnDetection + " or " + NotifyOnEvent)

// CampaignNotify selects immediate agent delivery for inference detections or
// the existing manifest-carried cloud ingest intent for committed episodes.
type CampaignNotify struct {
	// On is episode_committed, detection or event. Event selects an exact event name.
	On      string `json:"on" yaml:"on"`
	Event   string `json:"event,omitempty" yaml:"event,omitempty"`
	Webhook string `json:"webhook,omitempty" yaml:"webhook,omitempty"`
	// UnknownKeys lists keys inside the notify block this schema version does
	// not know. Unlike the rest of the campaign document, which rejects
	// unknown fields, the notify block is read by the cloud rather than the
	// device, so a newer cloud-side key must not brick deployment to an older
	// device; DeployCampaign warns instead. The list is deploy-time state, not
	// plan content: it is excluded from the stored plan and the revision hash.
	UnknownKeys []string `json:"-" yaml:"-"`
}

// UnmarshalYAML decodes the notify block by hand so unknown keys inside it are
// collected for a deploy-time warning instead of tripping the document-wide
// KnownFields rejection. Comparing the raw key scalar also sidesteps YAML 1.1
// resolving an unquoted "on" key as a boolean.
func (n *CampaignNotify) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("notify must be a mapping such as {on: " + NotifyOnEpisodeCommitted + "}")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		switch key {
		case "on":
			if err := node.Content[i+1].Decode(&n.On); err != nil {
				return fmt.Errorf("notify.on: %w", err)
			}
		case "event":
			if err := node.Content[i+1].Decode(&n.Event); err != nil {
				return fmt.Errorf("notify.event: %w", err)
			}
		case "webhook":
			if err := node.Content[i+1].Decode(&n.Webhook); err != nil {
				return fmt.Errorf("notify.webhook: %w", err)
			}
		default:
			n.UnknownKeys = append(n.UnknownKeys, key)
		}
	}
	return nil
}

// Campaign is a durable, device-local collection plan. Deploying arms
// event-triggered or continuous capture.
type Campaign struct {
	// Kind is the data document header's kind. A campaign is a collection;
	// the field exists so ParseCampaign's strict decoding accepts
	// "kind: collection", and it is never stored or hashed.
	Kind              string             `json:"-" yaml:"kind,omitempty"`
	Inference         *CampaignInference `json:"inference,omitempty" yaml:"inference,omitempty"`
	InferenceStatus   *InferenceStatus   `json:"inference_status,omitempty" yaml:"-"`
	Version           int                `json:"version" yaml:"version"`
	Name              string             `json:"name" yaml:"name"`
	Fleet             string             `json:"fleet,omitempty" yaml:"fleet,omitempty"`
	Sources           []CampaignSource   `json:"sources" yaml:"sources"`
	Capture           CampaignCapture    `json:"capture" yaml:"capture"`
	Upload            CampaignUpload     `json:"upload" yaml:"upload"`
	Retention         CampaignRetention  `json:"retention,omitempty" yaml:"retention,omitempty"`
	Export            CampaignExport     `json:"export" yaml:"export"`
	Models            map[string]string  `json:"models" yaml:"models,omitempty"`
	Privacy           []CampaignPrivacy  `json:"privacy" yaml:"privacy,omitempty"`
	Notify            *CampaignNotify    `json:"notify,omitempty" yaml:"notify,omitempty"`
	State             string             `json:"state" yaml:"-"`
	Revision          string             `json:"revision" yaml:"-"`
	DeployedUnixNanos int64              `json:"deployed_unix_nanos" yaml:"-"`
	Warnings          []string           `json:"warnings" yaml:"-"`
	Go2LiveOnly       bool               `json:"go2_live_only,omitempty" yaml:"go2_live_only,omitempty"`
	// Written only by the agent after checking the pairing owner. Never
	// accepted from a plan, returned in the API, or included in its revision.
	Go2Binding *Go2Binding `json:"go2_binding,omitempty" yaml:"-"`
}

type Go2Binding struct {
	PairedAtUnixNanos int64  `json:"paired_at_unix_nanos"`
	TenantUUID        string `json:"tenant_uuid,omitempty"`
	OrgID             int32  `json:"org_id,omitempty"`
	Local             bool   `json:"local,omitempty"`
}

// Go2Serial accepts only the entire front-camera identifier. These cameras
// never appear in the general camera inventory or match wildcard campaigns.
func (c Campaign) Go2Serial() string {
	if !c.Go2LiveOnly || len(c.Sources) != 1 {
		return ""
	}
	source := c.Sources[0].Camera
	serial, ok := strings.CutPrefix(source, "unitree:")
	if !ok {
		return ""
	}
	serial, ok = strings.CutSuffix(serial, ":front")
	if !ok || !inferenceEventRE.MatchString(serial) {
		return ""
	}
	return serial
}

func ParseCampaign(contents []byte) (Campaign, error) {
	var campaign Campaign
	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	decoder.KnownFields(true)
	if err := decoder.Decode(&campaign); err != nil {
		return Campaign{}, fmt.Errorf("parsing campaign YAML: %w", err)
	}
	// Only a clean end of input proves there was no second document. Testing
	// for a nil error accepted anything that failed to parse, so a plan with a
	// malformed second document deployed with the second document silently
	// dropped, and the operator's whole intent for it went nowhere with no
	// error anywhere. Any other error is that second document failing to
	// parse, and is reported as such.
	var trailing any
	switch err := decoder.Decode(&trailing); {
	case err == nil:
		return Campaign{}, errors.New("campaign YAML must contain exactly one document")
	case !errors.Is(err, io.EOF):
		return Campaign{}, fmt.Errorf("campaign YAML must contain exactly one document; the text after the first one does not parse: %w", err)
	}
	if err := campaign.validate(); err != nil {
		return Campaign{}, err
	}
	// Kind is only the header's spelling; clearing it keeps a parsed campaign
	// identical with or without "kind: collection", so re-marshalling never
	// sends the line to an older agent.
	campaign.Kind = ""
	campaign.State = "armed"
	if campaign.Models == nil {
		campaign.Models = map[string]string{}
	}
	if campaign.Privacy == nil {
		campaign.Privacy = []CampaignPrivacy{}
	}
	canonical, err := json.Marshal(campaign.planDigestInput())
	if err != nil {
		return Campaign{}, err
	}
	digest := sha256.Sum256(canonical)
	campaign.Revision = hex.EncodeToString(digest[:])
	return campaign, nil
}

// revisionSchema versions the field list below. A campaign's revision is the
// identity operators and the fleet backend use to tell "the plan changed" from
// "the same plan was redeployed", so what feeds it is part of the on-device
// schema and changes only with this number.
const revisionSchema = 2

// planDigestInput is the exact, enumerated set of author-declared plan fields
// the revision digest covers.
//
// It is an explicit map rather than a marshalled Campaign struct. Hashing the
// struct meant the digest covered every field the struct would ever have, so
// adding an unrelated field to Campaign in a later agent release changed the
// revision of every already-deployed campaign on every device that took the
// upgrade: an operator saw plans they had not touched appear to have been
// edited, and the fleet backend saw a fleet-wide plan change that never
// happened. The digest now covers what the author wrote and nothing else, so a
// new field is invisible to it until it is added here deliberately.
//
// The map is marshalled with encoding/json, which sorts object keys, so the
// encoding is deterministic without an ordering convention of its own.
//
// Include optional fields only when declared so older plans keep their digest.
// Bump revisionSchema when changing the representation of existing plans.
func (c Campaign) planDigestInput() map[string]any {
	sources := make([]map[string]any, 0, len(c.Sources))
	for _, source := range c.Sources {
		entry := map[string]any{
			"camera":               source.Camera,
			"audio":                source.Audio,
			"ros2":                 source.ROS2,
			"telemetry":            source.Telemetry,
			"calibration_revision": source.Calibration,
		}
		if capture := source.Capture; capture != nil {
			entry["capture"] = map[string]any{
				"mode":           capture.Mode,
				"interval":       capture.Interval,
				"rate":           capture.Rate,
				"pre":            capture.Pre,
				"post":           capture.Post,
				"trigger":        capture.Trigger,
				"fragment":       capture.Fragment,
				"max_resolution": capture.MaxResolution,
			}
			// Absent when unset, so plans deployed before store and preset
			// existed keep their revision.
			if capture.Store != "" {
				entry["capture"].(map[string]any)["store"] = capture.Store
			}
			if capture.Preset != "" {
				entry["capture"].(map[string]any)["preset"] = capture.Preset
			}
		}
		sources = append(sources, entry)
	}
	triggers := make([]map[string]any, 0, len(c.Capture.Triggers))
	for _, trigger := range c.Capture.Triggers {
		triggers = append(triggers, map[string]any{
			"event":             trigger.Event,
			"model_uncertainty": trigger.ModelUncertainty,
		})
	}
	privacy := make([]map[string]any, 0, len(c.Privacy))
	for _, transform := range c.Privacy {
		privacy = append(privacy, map[string]any{
			"name":     transform.Name,
			"revision": transform.Revision,
		})
	}
	plan := map[string]any{
		"revision_schema": revisionSchema,
		"version":         c.Version,
		"name":            c.Name,
		"fleet":           c.Fleet,
		"sources":         sources,
		"capture": map[string]any{
			"buffer":        c.Capture.Buffer,
			"drain":         c.Capture.Drain,
			"after_trigger": c.Capture.AfterTrigger,
			"triggers":      triggers,
		},
		"upload": map[string]any{
			"when":        c.Upload.When,
			"destination": c.Upload.Destination,
			"max_rate":    c.Upload.MaxRate,
		},
		"retention": map[string]any{"local_quota": c.Retention.LocalQuota},
		"export":    map[string]any{"annotation": c.Export.Annotation},
		"models":    c.Models,
		"privacy":   privacy,
	}
	if c.Go2LiveOnly {
		plan["go2_live_only"] = true
	}
	if c.Capture.Mode != "" {
		plan["capture"].(map[string]any)["mode"] = c.Capture.Mode
	}
	if c.Notify != nil {
		// Only the fields this schema version knows. UnknownKeys is deploy-time
		// state a newer cloud may add and is deliberately excluded, exactly as
		// it is excluded from the stored plan.
		plan["notify"] = map[string]any{"on": c.Notify.On, "webhook": c.Notify.Webhook, "event": c.Notify.Event}
	}
	if i := c.Inference; i != nil {
		plan["inference"] = map[string]any{
			"model": i.Model, "revision": i.Revision, "labels": i.Labels,
			"threshold": i.Threshold, "rate": i.Rate, "event": i.Event,
			"clear_after": i.ClearAfter, "cooldown": i.Cooldown, "enabled": i.Enabled,
		}
		// Preserve revisions of existing Transformers campaigns.
		if i.Task != "" {
			plan["inference"].(map[string]any)["task"] = i.Task
		}
		if i.Backend != "" {
			plan["inference"].(map[string]any)["backend"] = i.Backend
		}
		if i.ModelFile != "" {
			plan["inference"].(map[string]any)["model_file"] = i.ModelFile
		}
		// Only when set, so campaigns that predate accelerators keep their
		// revisions. An explicit auto is a different revision from an absent
		// field, as an explicit transformers backend is.
		if i.Accelerator != "" {
			plan["inference"].(map[string]any)["accelerator"] = i.Accelerator
		}
	}
	return plan
}

// validateUploadDestination checks the host or host:port (optionally written as
// an http(s):// URL) that upload.destination may override the ingest endpoint
// with. It rejects a value that carries no host, whitespace, or a path, so a
// plan that names a destination names a dialable endpoint and nothing more. The
// agent strips the same scheme and path at dial time (normalizeEndpoint); this
// is the author-facing check at deploy.
func validateUploadDestination(dest string) error {
	h := strings.TrimSpace(dest)
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	if h == "" {
		return errors.New("names no host")
	}
	if strings.ContainsAny(h, " \t\r\n") {
		return errors.New("contains whitespace")
	}
	return nil
}

func (c Campaign) validate() error {
	if c.Kind != "" && c.Kind != datadoc.DefaultKind {
		return fmt.Errorf("kind %q is not a campaign; a campaign has kind collection or no kind", c.Kind)
	}
	if c.Version == 0 {
		return fmt.Errorf("version is required; this agent supports campaign version %d", CampaignVersion)
	}
	if c.Version != CampaignVersion {
		return fmt.Errorf("campaign version %d is not supported; this agent supports up to version %d", c.Version, CampaignVersion)
	}
	if c.Name == "" || safeName(c.Name) != c.Name || len(c.Name) > 128 {
		return errors.New("campaign name must use only letters, numbers, '.', '-' or '_'")
	}
	if len(c.Sources) == 0 {
		return errors.New("campaign must define at least one source")
	}
	for i, source := range c.Sources {
		// A selector that is present but holds nothing but whitespace is
		// rejected outright rather than counted as absent. Validation trimmed
		// before testing while resolution did not, so `camera: "  "` beside a
		// real audio selector validated as a one-kind source and then took the
		// camera branch at resolution, where an empty selector substring-matched
		// every camera detail on the device and the audio source was never
		// resolved at all. The plan recorded a camera the author did not choose
		// and dropped the microphone they did.
		for _, selector := range []struct{ field, value string }{
			{"camera", source.Camera}, {"audio", source.Audio}, {"ros2", source.ROS2},
		} {
			if selector.value != "" && strings.TrimSpace(selector.value) == "" {
				return fmt.Errorf("sources[%d].%s is blank; remove the key or name a source", i, selector.field)
			}
		}
		kinds := 0
		if source.Camera != "" {
			kinds++
		}
		if source.Audio != "" {
			kinds++
		}
		if source.ROS2 != "" {
			kinds++
		}
		if source.Telemetry {
			kinds++
		}
		if kinds != 1 {
			return fmt.Errorf("sources[%d] must select exactly one of camera, audio, ros2, or telemetry", i)
		}
		if source.Camera != "" && source.Capture.DetectionsOnly() && (!c.Inference.IsEnabled() || c.Inference.Task == "image-classification") {
			return fmt.Errorf("sources[%d].capture: store: detections requires enabled object detection", i)
		}
		if err := validateSourceCapture(source); err != nil {
			return fmt.Errorf("sources[%d].capture: %w", i, err)
		}
	}
	buffer, err := time.ParseDuration(c.Capture.Buffer)
	if err != nil || buffer < 0 || buffer > preRollWindow {
		return fmt.Errorf("capture.buffer must be a duration from 0s through %s", preRollWindow)
	}
	if c.Capture.Drain != "" {
		drain, drainErr := time.ParseDuration(c.Capture.Drain)
		if drainErr != nil || drain < 0 || drain > maxSealDrain {
			return fmt.Errorf("capture.drain must be a duration from 0s through %s", maxSealDrain)
		}
	}
	after, err := time.ParseDuration(c.Capture.AfterTrigger)
	if err != nil || after <= 0 || after > 24*time.Hour {
		return errors.New("capture.after_trigger must be a duration greater than 0s and no more than 24h")
	}
	switch c.Capture.Mode {
	case "", "triggered":
		if len(c.Capture.Triggers) == 0 {
			return errors.New("capture.triggers must contain at least one trigger")
		}
	case CaptureModeContinuous:
		if len(c.Capture.Triggers) != 0 {
			return errors.New("omit capture.triggers when capture.mode is continuous")
		}
	default:
		return errors.New("capture.mode must be triggered or continuous")
	}
	for i, trigger := range c.Capture.Triggers {
		if (trigger.Event == "") == (trigger.ModelUncertainty == "") {
			return fmt.Errorf("capture.triggers[%d] must define exactly one event or model.uncertainty", i)
		}
		if trigger.ModelUncertainty != "" {
			if _, err := parseUncertaintyTrigger(trigger.ModelUncertainty); err != nil {
				return fmt.Errorf("capture.triggers[%d]: %w", i, err)
			}
		}
	}
	switch c.Upload.When {
	case "always", "wifi", "manual":
	default:
		return errors.New("upload.when must be one of always, wifi, or manual")
	}
	if c.Upload.MaxRate != "" {
		if _, err := parseByteRate(c.Upload.MaxRate); err != nil {
			return fmt.Errorf("upload.max_rate: %w", err)
		}
	}
	if c.Upload.Destination != "" {
		if err := validateUploadDestination(c.Upload.Destination); err != nil {
			return fmt.Errorf("upload.destination: %w", err)
		}
	}
	if c.Retention.LocalQuota != "" {
		if _, err := parseByteSize(c.Retention.LocalQuota); err != nil {
			return fmt.Errorf("retention.local_quota: %w", err)
		}
	}
	if c.Export.Annotation == "" {
		return errors.New("export.annotation is required")
	}
	for i, transform := range c.Privacy {
		if strings.TrimSpace(transform.Name) == "" {
			return fmt.Errorf("privacy[%d].name is required", i)
		}
	}
	if err := c.Inference.validate(); err != nil {
		return err
	}
	if c.Go2LiveOnly {
		if c.Capture.Mode == CaptureModeContinuous || c.Go2Serial() == "" || !c.Sources[0].Capture.DetectionsOnly() || !c.Inference.IsEnabled() ||
			len(c.Inference.Labels) != 1 || c.Inference.Labels[0] != "person" {
			return errors.New("go2_live_only requires one unitree:<serial>:front camera with store: detections and labels: [person]")
		}
		if buffer != 0 || c.Upload.When != "manual" || c.Upload.Destination != "" || c.Notify != nil || c.Fleet != "" {
			return errors.New("go2_live_only requires buffer: 0s, upload.when: manual and no destination, notifications or fleet")
		}
	} else if c.Capture.Mode == CaptureModeContinuous || c.Inference.IsEnabled() {
		for _, source := range c.Sources {
			if strings.HasPrefix(strings.TrimSpace(source.Camera), "unitree:") {
				return errors.New("a paired Go2 camera requires a manual recording or go2_live_only: true")
			}
		}
	}
	if c.Inference != nil {
		camera := false
		matched := false
		for _, source := range c.Sources {
			camera = camera || source.Camera != ""
		}
		for _, trigger := range c.Capture.Triggers {
			matched = matched || trigger.Event == c.Inference.Event
		}
		if !camera || !matched {
			return errors.New("inference requires a camera source and a capture trigger matching inference.event")
		}
	}
	if c.Notify != nil && (c.Notify.On == NotifyOnDetection || c.Notify.On == NotifyOnEvent) {
		if len(c.Notify.UnknownKeys) > 0 {
			return fmt.Errorf("unknown immediate notification fields: %s", strings.Join(c.Notify.UnknownKeys, ", "))
		}
		if c.Notify.On == NotifyOnDetection && c.Inference == nil {
			return errors.New("notify.on: detection requires inference")
		}

		if c.Notify.Webhook != "" {
			endpoint, err := url.Parse(c.Notify.Webhook)
			if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Fragment != "" || len(c.Notify.Webhook) > 2048 {
				return errors.New("notify.webhook must be an absolute HTTP(S) URL without userinfo or fragment, at most 2048 bytes")
			}
		}
	} else if c.Notify != nil && c.Notify.Webhook != "" {
		return errors.New("notify.webhook requires notify.on: detection or event")
	}

	if c.Notify != nil {
		if c.Notify.On == NotifyOnEvent && !inferenceEventRE.MatchString(c.Notify.Event) {
			return errors.New("notify.event must use 1..128 letters, numbers, dots, hyphens or underscores")
		}
		if c.Notify.On != NotifyOnEvent && c.Notify.Event != "" {
			return errors.New("notify.event requires notify.on: event")
		}
	}

	if c.Notify != nil && c.Notify.On != NotifyOnEpisodeCommitted && c.Notify.On != NotifyOnDetection && c.Notify.On != NotifyOnEvent {
		return fmt.Errorf("notify.on %q is not supported: %w", c.Notify.On, ErrUnsupportedNotifyOn)
	}
	return nil
}

func (c Campaign) BufferDuration() time.Duration {
	d, _ := time.ParseDuration(c.Capture.Buffer)
	return d
}

// DrainDuration is the interval for late application records. Continuous capture
// defaults to sealing immediately to start the next segment.
func (c Campaign) DrainDuration() time.Duration {
	if c.Capture.Drain == "" {
		if c.Capture.Mode == CaptureModeContinuous {
			return 0
		}
		return DefaultSealDrain
	}
	d, _ := time.ParseDuration(c.Capture.Drain)
	return d
}

func (c Campaign) AfterTriggerDuration() time.Duration {
	d, _ := time.ParseDuration(c.Capture.AfterTrigger)
	return d
}

// preRollParameterConflicts names the camera sources whose explicit stream
// parameters this campaign's pre-roll will not honor, so deployment can warn
// while the operator can still change the plan.
//
// A camera source that is armed for pre-roll subscribes to the producer WITHOUT
// asserting stream parameters, because arming must never take a running camera
// away from a viewer, and because asserting them at the trigger would change the
// sequence parameter set mid-clip, which costs the episode its browser-playable
// rendering. The consequence is that an armed source records at whatever the
// producer is already running, so an explicit max_resolution or rate on that
// same source is requested but not achieved.
//
// Only sources that are actually armed conflict. Snapshot-mode camera sources
// are never armed (snapshot capture writes sparse independent stills, not a
// continuous ring), so their explicit parameters are still honored through the
// normal capture join and they are deliberately not named here.
func preRollParameterConflicts(c Campaign) []string {
	if c.BufferDuration() <= 0 {
		return nil
	}
	var conflicts []string
	for i, source := range c.Sources {
		if source.Camera == "" || source.Capture == nil {
			continue
		}
		if source.Capture.EffectiveMode() != "continuous" {
			continue
		}
		var explicit []string
		if source.Capture.MaxResolution != "" {
			explicit = append(explicit, "max_resolution "+source.Capture.MaxResolution)
		}
		if source.Capture.Rate > 0 {
			explicit = append(explicit, fmt.Sprintf("rate %g", source.Capture.Rate))
		}
		if len(explicit) > 0 {
			conflicts = append(conflicts, fmt.Sprintf("sources[%d] (%s, %s)", i, source.describe(), strings.Join(explicit, " and ")))
		}
	}
	return conflicts
}

// Resolution keys capture policies by source, so only the last capture block
// of a repeated camera takes effect.
func repeatedCameraSelectors(c Campaign) []string {
	listed := map[string]int{}
	var repeated []string
	for _, source := range c.Sources {
		selector := strings.TrimSpace(source.Camera)
		if selector == "" {
			continue
		}
		listed[selector]++
		if listed[selector] == 2 {
			repeated = append(repeated, "camera:"+selector)
		}
	}
	return repeated
}

func (m *Manager) campaignDir() string { return m.location.CampaignDir }

func (m *Manager) DeployCampaign(contents []byte) (Campaign, error) {
	return m.DeployBoundCampaign(contents, nil)
}

// DeployBoundCampaign atomically stores the private pairing with the approved plan.
func (m *Manager) DeployBoundCampaign(contents []byte, binding *Go2Binding) (Campaign, error) {
	campaign, err := ParseCampaign(contents)
	if err != nil {
		return Campaign{}, err
	}
	if campaign.Go2LiveOnly != (binding != nil) || binding != nil && binding.PairedAtUnixNanos <= 0 {
		return Campaign{}, errors.New("Go2 live detection requires an approved pairing")
	}
	campaign.Go2Binding = binding
	if err := m.checkDeployableAudioSources(campaign); err != nil {
		return Campaign{}, err
	}
	campaign.DeployedUnixNanos = time.Now().UnixNano()
	campaign.Warnings = append(campaign.Warnings, m.legacyAudioSelectorWarnings(campaign)...)
	if absent := m.unpublishedROS2Selectors(campaign); len(absent) > 0 {
		campaign.Warnings = append(campaign.Warnings, "no healthy ROS 2 graph currently publishes these selectors; the campaign still deploys, and a trigger records its other sources and marks the absent one in the episode manifest: "+strings.Join(absent, ", "))
	}
	if campaign.BufferDuration() > 0 {
		m.mu.Lock()
		keeps := m.keepsPreRoll
		m.mu.Unlock()
		var unbuffered []string
		for _, source := range campaign.Sources {
			if (source.Audio != "" || source.ROS2 != "") && (keeps == nil || !keeps(source)) {
				unbuffered = append(unbuffered, source.describe())
			}
		}
		if len(unbuffered) > 0 {
			campaign.Warnings = append(campaign.Warnings, "these sources keep no pre-trigger buffer on this device, so they start at the trigger and report their achieved offset: "+strings.Join(unbuffered, ", "))
		}
	}
	var pendingModes []string
	for i, source := range campaign.Sources {
		if mode := source.Capture.EffectiveMode(); !implementedCaptureModes[source.kind()][mode] {
			pendingModes = append(pendingModes, fmt.Sprintf("sources[%d] (%s, mode %s)", i, source.describe(), mode))
		}
	}
	if len(pendingModes) > 0 {
		campaign.Warnings = append(campaign.Warnings, "these capture modes are not implemented yet for their source kind; the sources record continuously for now: "+strings.Join(pendingModes, ", "))
	}
	if conflicts := preRollParameterConflicts(campaign); len(conflicts) > 0 {
		campaign.Warnings = append(campaign.Warnings, "pre-roll and explicit camera stream parameters are mutually exclusive in this release; a buffered camera arms a standby subscription that asserts no stream parameters, so both the pre-roll and the live tail record at the producer's running parameters and the explicit max_resolution or rate is reported as requested but not achieved in the episode manifest: "+strings.Join(conflicts, ", "))
	}
	if repeated := repeatedCameraSelectors(campaign); len(repeated) > 0 {
		campaign.Warnings = append(campaign.Warnings, "these cameras are listed more than once. The last capture block applies unless any matching selector specifies store: detections, which excludes camera footage. List each camera once and use store: both to keep video and frames: "+strings.Join(repeated, ", "))
	}
	if campaign.Retention.LocalQuota != "" {
		campaign.Warnings = append(campaign.Warnings, "retention.local_quota is recorded with the plan, but this release enforces only the device-wide storage quota")
	}
	if campaign.Notify != nil && len(campaign.Notify.UnknownKeys) > 0 {
		campaign.Warnings = append(campaign.Warnings, "notify has unknown keys this agent ignores: "+strings.Join(campaign.Notify.UnknownKeys, ", "))
	}
	dir := m.campaignDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return Campaign{}, err
	}
	b, err := json.MarshalIndent(campaign, "", "  ")
	if err != nil {
		return Campaign{}, err
	}
	b = append(b, '\n')
	// Serialized, and written through atomicfile.
	//
	// Two deploys of the same campaign name used to race on one fixed
	// temporary filename, <name>.json.tmp: both opened it, both wrote into it,
	// and the file that was renamed into place held one plan's bytes overlaid
	// with the other's. A campaign plan that is a blend of two deploys is not
	// something either operator asked for, and nothing downstream can detect
	// it, because the result is still valid JSON. atomicfile takes a unique
	// temporary name per write and fsyncs the file and the directory, so the
	// loser of the race is overwritten whole rather than interleaved, and a
	// power cut cannot leave an empty plan behind.
	m.campaignMu.Lock()
	defer m.campaignMu.Unlock()
	if previous, err := m.Campaign(campaign.Name); err == nil && (previous.Go2LiveOnly != campaign.Go2LiveOnly || previous.Go2Serial() != campaign.Go2Serial()) {
		return Campaign{}, errors.New("a Go2 live campaign needs a separate name for each paired camera")
	}
	// A disarmed campaign stays disarmed when it is deployed again. Disarming
	// is an operator's decision to switch the campaign off on this device, and
	// a redeploy (an edited threshold, a teammate's push, a fleet sending the
	// plan again) must not quietly switch recording back on. Arming is one
	// explicit command, and the deploy output says the campaign is disarmed.
	keptDisarmed := false
	if previous, err := m.Campaign(campaign.Name); err == nil && previous.State == CampaignStateDisarmed {
		campaign.State, keptDisarmed = CampaignStateDisarmed, true
		if b, err = json.MarshalIndent(campaign, "", "  "); err != nil {
			return Campaign{}, err
		}
		b = append(b, '\n')
	}
	if err := atomicfile.Write(filepath.Join(dir, campaign.Name+".json"), b, 0o640); err != nil {
		return Campaign{}, err
	}
	if keptDisarmed {
		// Said to this deploy only, not stored with the plan, where it would
		// outlive the next arm.
		campaign.Warnings = append(campaign.Warnings, "campaign "+campaign.Name+" is disarmed on this device and stays disarmed: the new plan is stored, but nothing runs until it is armed with `wendy data campaign arm "+campaign.Name+"`")
	}
	return campaign, nil
}

func (m *Manager) Campaign(name string) (Campaign, error) {
	if name == "" || safeName(name) != name {
		return Campaign{}, ErrInvalidCampaignName
	}
	var campaign Campaign
	b, err := os.ReadFile(filepath.Join(m.campaignDir(), name+".json"))
	if err != nil {
		return Campaign{}, err
	}
	if err := json.Unmarshal(b, &campaign); err != nil {
		return Campaign{}, err
	}
	return campaign, nil
}

func (m *Manager) Campaigns() ([]Campaign, error) {
	entries, err := os.ReadDir(m.campaignDir())
	if errors.Is(err, os.ErrNotExist) {
		return []Campaign{}, nil
	}
	if err != nil {
		return nil, err
	}
	var campaigns []Campaign
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		campaign, err := m.Campaign(strings.TrimSuffix(entry.Name(), ".json"))
		if err == nil {
			campaigns = append(campaigns, campaign)
		}
	}
	sort.Slice(campaigns, func(i, j int) bool { return campaigns[i].Name < campaigns[j].Name })
	return campaigns, nil
}

// ResolveCampaignSources maps semantic campaign selectors onto the current
// device source inventory. A ROS 2 topic selector resolves to that topic's own
// source, so the episode records that topic and nothing else; the requested
// topics are still preserved in the manifest. Camera capture policies are
// returned keyed by resolved source ID so the capture adapter can honor them;
// ROS 2 and telemetry policies are not plumbed because those adapters
// implement only continuous capture (deployment warns).
func (m *Manager) ResolveCampaignSources(campaign Campaign) ([]string, []string, map[string]*SourceCapture, error) {
	ids, topics, captures, _, err := m.resolveCampaignSources(context.Background(), campaign, false)
	return ids, topics, captures, err
}

// ResolveCampaignSourcesDegrading records absent ROS 2 selectors in the manifest.
// Continuous campaigns also report unavailable cameras and microphones so other
// sources keep recording until the next segment rechecks the inventory.
func (m *Manager) ResolveCampaignSourcesDegrading(ctx context.Context, campaign Campaign) ([]string, []string, map[string]*SourceCapture, []Source, error) {
	ids, topics, captures, unresolved, err := m.resolveCampaignSources(ctx, campaign, true)
	// Inference can still select these cameras. No footage enters the episode.
	ids = slices.DeleteFunc(ids, func(id string) bool { return captures[id].DetectionsOnly() })
	return ids, topics, captures, unresolved, err
}

// ROS2AbsentDetail explains a ROS 2 source entry that names a selector nothing
// published when the episode opened.
const ROS2AbsentDetail = "no healthy ROS 2 graph published this selector when the episode was triggered; the episode recorded its other sources"

func (m *Manager) resolveCampaignSources(ctx context.Context, campaign Campaign, degrade bool) ([]string, []string, map[string]*SourceCapture, []Source, error) {
	if campaign.Go2LiveOnly {
		return nil, nil, nil, nil, errors.New(go2UnattendedDetail)
	}
	continuous := degrade && campaign.Capture.Mode == CaptureModeContinuous
	all := m.sortedSources(ctx, degrade && !continuous && !campaign.Inference.IsEnabled())
	selected := map[string]bool{"applications": true}
	captures := map[string]*SourceCapture{}
	var topics []string
	absent := map[string]Source{}
	for _, requested := range campaign.Sources {
		var selector, kind string
		var ids []string
		var err error
		switch {
		case requested.Telemetry:
			selected["telemetry"] = true
			continue
		case requested.ROS2 != "":
			selector, kind = requested.ROS2, "ros2"
			topics = append(topics, selector)
			ids, err = resolveROS2Selector(all, selector)
		case requested.Camera != "":
			selector, kind = requested.Camera, "camera"
			if continuous && strings.HasPrefix(strings.TrimSpace(selector), "unitree:") {
				return nil, nil, nil, nil, errors.New(go2UnattendedDetail)
			}
			ids, err = campaign.camerasNamedBy(all, selector)
		case requested.Audio != "":
			selector, kind = requested.Audio, "audio"
			ids, err = audioNamedBy(all, selector)
			if len(ids) == 1 && ids[0] != selector && IsLegacyAudioSourceID(strings.TrimSpace(selector)) {
				m.Warnf("campaign %q: audio selector %q is a deprecated microphone ID and resolved to %s; it can change after a reboot or a replug, so deploy the plan with audio: %s", campaign.Name, selector, ids[0], ids[0])
			}
		default:
			continue
		}
		listedAbsent := false
		if continuous && strings.TrimSpace(selector) == "*" && (kind == "camera" || kind == "audio") {
			for _, source := range all {
				if source.Kind != kind || RecordedByDefault(source) {
					continue
				}
				source.Healthy = false
				source.Detail = strings.TrimSpace(source.Detail + " " + source.UnusableReason)
				absent[source.ID] = source
				listedAbsent = true
			}
		}
		if err != nil {
			if !continuous && !(degrade && kind == "ros2") {
				return nil, nil, nil, nil, err
			}
			if !listedAbsent {
				id := strings.TrimSpace(selector)
				if !strings.HasPrefix(id, kind+":") {
					id = kind + ":" + id
				}
				detail := err.Error()
				if kind == "ros2" {
					detail = ROS2AbsentDetail + ": " + detail
				}
				absent[id] = Source{ID: id, Kind: kind, Detail: detail}
			}
			continue
		}
		for _, id := range ids {
			selected[id] = true
			recordWith(captures, id, requested.Capture)
		}
	}
	ids := make([]string, 0, len(selected))
	for id := range selected {
		ids = append(ids, id)
	}
	var unresolved []Source
	for _, source := range absent {
		if !selected[source.ID] {
			unresolved = append(unresolved, source)
		}
	}
	sort.Slice(unresolved, func(i, j int) bool { return unresolved[i].ID < unresolved[j].ID })
	sort.Strings(ids)
	sort.Strings(topics)
	return ids, topics, captures, unresolved, nil
}

const go2UnattendedDetail = "Direct Go2 camera capture requires a manual request from the pairing owner."

func audioNamedBy(all []Source, selector string) ([]string, error) {
	if strings.TrimSpace(selector) != "*" {
		id, err := resolveKindSelector(all, "audio", selector)
		if err != nil {
			return nil, err
		}
		return []string{id}, nil
	}
	var ids []string
	for _, source := range all {
		if source.Kind == "audio" && source.Healthy {
			ids = append(ids, source.ID)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("no healthy audio inputs are available for audio: *")
	}
	return ids, nil
}

// ResolveCampaignCameraSources resolves only a campaign's camera selectors,
// independently of every other selector in the plan.
//
// Arming pre-roll needs the camera sources and nothing else, so it must not be
// held hostage by an unrelated selector: resolving the whole plan meant that one
// ROS 2 topic that had not been published yet silently disarmed the camera ring
// for the entire campaign, and the first trigger then opened with no pre-roll at
// all. An unresolvable camera selector is still an error, because that one names
// the source arming is about.
func (m *Manager) ResolveCampaignCameraSources(campaign Campaign) ([]Source, error) {
	if !slices.ContainsFunc(campaign.Sources, func(s CampaignSource) bool {
		return s.Camera != "" && !s.Capture.DetectionsOnly()
	}) {
		return nil, nil
	}
	cameras, err := campaign.CameraListings(m.Sources(context.Background()))
	if err != nil {
		return nil, err
	}
	// A wildcard must not arm a recording for a camera that a second
	// selector explicitly limits to detections (or vice versa).
	detectionsOnly := make(map[string]bool)
	for _, camera := range cameras {
		if camera.Capture.DetectionsOnly() {
			detectionsOnly[camera.ID] = true
		}
	}
	return slices.DeleteFunc(cameras, func(s Source) bool { return detectionsOnly[s.ID] }), nil
}

// CameraListings resolves only the camera selectors against one inventory.
// Inference needs every selected camera, even one that stores no footage.
func (c Campaign) CameraListings(all []Source) ([]Source, error) {
	var cameras []Source
	for _, requested := range c.Sources {
		if requested.Camera == "" {
			continue
		}
		named, err := c.camerasNamedBy(all, requested.Camera)
		if err != nil {
			return nil, err
		}
		cameras = append(cameras, listingsOf(named, requested.Capture)...)
	}
	return cameras, nil
}

// camerasNamedBy resolves one camera selector against the device's sources:
// every healthy camera for "*", else the one camera the selector names.
func (c Campaign) camerasNamedBy(all []Source, selector string) ([]string, error) {
	if (c.Go2LiveOnly || c.Capture.Mode == CaptureModeContinuous) && strings.HasPrefix(strings.TrimSpace(selector), "unitree:") {
		return nil, errors.New(go2UnattendedDetail)
	}
	if strings.TrimSpace(selector) != "*" {
		id, err := resolveCameraSelector(all, selector)
		if err != nil {
			return nil, err
		}
		return []string{id}, nil
	}
	var cameras []string
	for _, source := range all {
		if source.Kind == "camera" && RecordedByDefault(source) {
			cameras = append(cameras, source.ID)
		}
	}
	if len(cameras) == 0 {
		return nil, errors.New("no healthy cameras are available for camera: *")
	}
	return cameras, nil
}

// Detections-only takes precedence over any overlapping media selection.
// Otherwise, for a camera a plan lists more than once, a trigger
// hands its capture the block of the last listing that has one. A camera
// armed for pre-roll goes on recording by the listing it was armed with
// instead, so with a buffer that listing decides, not this block.
func recordWith(captures map[string]*SourceCapture, camera string, capture *SourceCapture) {
	if capture != nil && !captures[camera].DetectionsOnly() {
		captures[camera] = capture
	}
}

// listingsOf is the rule for arming: it is handed every listing of a camera,
// each with the capture block of that listing, in the plan's order.
func listingsOf(cameras []string, capture *SourceCapture) []Source {
	listings := make([]Source, 0, len(cameras))
	for _, id := range cameras {
		listings = append(listings, Source{ID: id, Kind: "camera", Capture: capture})
	}
	return listings
}

// CamerasAmong resolves the campaign's camera selectors against sources, by
// the rules a trigger and arming resolve them with, and discovers nothing
// itself. recorded holds each camera once, sorted by ID, with the capture block
// a trigger hands its capture (recordWith); listed holds what arming is
// handed. Which of the two a recording follows is the capture adapter's to
// say: a camera it armed keeps its armed listing. A selector that names no
// camera among sources is passed over.
func (c Campaign) CamerasAmong(sources []Source) (recorded, listed []Source) {
	sources = append([]Source(nil), sources...)
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })
	captures := map[string]*SourceCapture{}
	selected := map[string]bool{}
	for _, requested := range c.Sources {
		if requested.Camera == "" {
			continue
		}
		named, err := c.camerasNamedBy(sources, requested.Camera)
		if err != nil {
			continue
		}
		for _, id := range named {
			selected[id] = true
			recordWith(captures, id, requested.Capture)
		}
		listed = append(listed, listingsOf(named, requested.Capture)...)
	}
	for id := range selected {
		recorded = append(recorded, Source{ID: id, Kind: "camera", Capture: captures[id]})
	}
	sort.Slice(recorded, func(i, j int) bool { return recorded[i].ID < recorded[j].ID })
	return recorded, listed
}

// resolveROS2Selector maps a campaign `ros2:` selector onto discovered source
// identifiers. Three spellings resolve, and every one of them has to keep
// working because campaign YAML is deployed to devices in the field.
//
//   - A topic name, "/lidar/points": the topic's own source on every healthy
//     graph that publishes it. This is the spelling the documentation has
//     always shown, and it is the one that used to silently select the whole
//     DDS domain, so a plan asking for the lidar recorded every camera and
//     every inertial measurement unit topic on the robot as well.
//   - A full per-topic identifier, "ros2:rmw_cyclonedds_cpp:domain-42:/scan":
//     that exact source, no graph search.
//   - Anything else, which includes the domain-level identifier a plan written
//     before per-topic sources existed names ("ros2:rmw_cyclonedds_cpp:domain-42",
//     with or without the "ros2:" prefix): the whole domain, still recorded
//     with `ros2 bag record -a`. An unrecognized selector selects every healthy
//     domain, which is exactly what this function did for every selector before
//     per-topic sources existed, so no deployed plan changes meaning except the
//     topic selectors, which now mean what they say.
//
// A topic selector that names a topic no healthy graph publishes is an error
// rather than a fallback to the whole domain. Falling back would resurrect the
// bug this addresses, and the alternative failure, a sealed and uploaded
// episode holding none of the data the plan asked for, is the one this package
// already refuses for audio sources.
func resolveROS2Selector(all []Source, selector string) ([]string, error) {
	healthyROS2 := func(source Source) bool { return source.Kind == "ros2" && source.Healthy }

	// A selector that parses as a source identifier names exactly one thing.
	// Accept it with or without the "ros2:" prefix, because a person copying a
	// domain out of `wendy data sources` may keep or drop it.
	candidates := []string{selector, ROS2SourcePrefix + selector}
	for _, candidate := range candidates {
		wantDomain, wantTopic, ok := ParseROS2SourceID(candidate)
		if !ok {
			continue
		}
		var ids []string
		for _, source := range all {
			if !healthyROS2(source) {
				continue
			}
			domainID, topic, parsed := ParseROS2SourceID(source.ID)
			if parsed && domainID == wantDomain && topic == wantTopic {
				ids = append(ids, source.ID)
			}
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("no healthy ROS 2 source %s is available", candidate)
		}
		return ids, nil
	}

	if strings.HasPrefix(selector, "/") {
		var ids []string
		for _, source := range all {
			if !healthyROS2(source) {
				continue
			}
			if _, topic, ok := ParseROS2SourceID(source.ID); ok && topic == selector {
				ids = append(ids, source.ID)
			}
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("no healthy ROS 2 graph publishes topic %s", selector)
		}
		return ids, nil
	}

	var ids []string
	domains := map[string]bool{}
	for _, source := range all {
		if !healthyROS2(source) {
			continue
		}
		if domain, topic, ok := ParseROS2SourceID(source.ID); ok && topic == "" {
			ids = append(ids, source.ID)
			domains[domain] = true
		}
	}
	if strings.TrimSpace(selector) == "*" {
		// In-agent sensor channels only advertise individual topics. Record
		// them directly when no whole-domain source covers their graph.
		for _, source := range all {
			if domain, topic, ok := ParseROS2SourceID(source.ID); healthyROS2(source) && ok && topic != "" && !domains[domain] {
				ids = append(ids, source.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no healthy ROS 2 graph is available for %s", selector)
	}
	return ids, nil
}

// checkDeployableAudioSources refuses a campaign whose audio selector does not
// name a healthy source, at deploy rather than at the first trigger.
//
// Resolution used to happen only in triggerCampaign, so a plan naming a source
// that can never yield audio deployed cleanly and failed much later, or worse
// resolved to an endpoint that streams digital silence forever: a sealed,
// checksummed, uploaded episode full of nothing, with clean drop accounting and
// no error at any layer. Deploy is the last moment an operator is present to
// read the reason, so it is where the refusal belongs.
//
// It reuses resolveKindSelector so deploy and trigger cannot disagree about
// what resolves, and is scoped to audio: camera and ROS 2 selectors keep their
// existing deploy behavior.
func (m *Manager) checkDeployableAudioSources(campaign Campaign) error {
	var all []Source
	loaded := false
	for _, requested := range campaign.Sources {
		if requested.Audio == "" || strings.TrimSpace(requested.Audio) == "*" {
			continue
		}
		if !loaded {
			all, loaded = m.Sources(context.Background()), true
		}
		if _, err := resolveKindSelector(all, "audio", requested.Audio); err == nil {
			continue
		}
		// Name the reason, not just the miss: when the selector does match an
		// enumerated source that is merely unhealthy, its detail already says
		// why and what to check.
		if unhealthy, ok := matchUnhealthySource(all, "audio", requested.Audio); ok {
			return fmt.Errorf("audio source %q resolves to %s, which is unhealthy and would record silence: %s",
				requested.Audio, unhealthy.ID, unhealthy.Detail)
		}
		if selector := strings.TrimSpace(requested.Audio); IsLegacyAudioSourceID(selector) {
			return fmt.Errorf("audio source %q does not name a healthy capture source on this device: %s", requested.Audio, legacyAudioIDHint(selector))
		}
		return fmt.Errorf("audio source %q does not name a healthy capture source on this device", requested.Audio)
	}
	return nil
}

// legacyAudioSelectorWarnings names every audio selector written as an
// old-style microphone ID ("audio:<n>"). The plan still deploys and the
// selector still resolves, through the microphone's alias, but only for as long
// as the number keeps meaning that microphone; the warning says which stable ID
// it means today, so the operator can write that instead.
func (m *Manager) legacyAudioSelectorWarnings(campaign Campaign) []string {
	var warnings []string
	var all []Source
	loaded := false
	for i, requested := range campaign.Sources {
		selector := strings.TrimSpace(requested.Audio)
		if !IsLegacyAudioSourceID(selector) {
			continue
		}
		if !loaded {
			all, loaded = m.Sources(context.Background()), true
		}
		id, err := resolveKindSelector(all, "audio", selector)
		if err != nil || id == selector {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("sources[%d] audio: %q is a deprecated microphone ID, a session-local number that can change after a reboot or a replug; it resolves to %s on this device now, so write audio: %s instead", i, requested.Audio, id, id))
	}
	return warnings
}

// unpublishedROS2Selectors names the campaign's ROS 2 selectors that no healthy
// graph publishes right now.
//
// It WARNS where checkDeployableAudioSources refuses, and the asymmetry is
// deliberate. An audio selector that does not resolve names a capture device
// that either exists on the board or does not, so deploy is the last moment an
// operator can be told. A ROS 2 topic is published by a node that legitimately
// comes and goes: a plan is routinely deployed before the node that publishes
// its topic is running, so refusing here would make correct plans undeployable.
// The trigger degrades rather than aborting (see
// ResolveCampaignSourcesDegrading), so the warning is the operator's early
// notice, not the last line of defence.
func (m *Manager) unpublishedROS2Selectors(campaign Campaign) []string {
	var absent []string
	var all []Source
	loaded := false
	for _, requested := range campaign.Sources {
		if requested.ROS2 == "" {
			continue
		}
		if !loaded {
			all, loaded = m.Sources(context.Background()), true
		}
		if _, err := resolveROS2Selector(all, requested.ROS2); err != nil {
			absent = append(absent, strconv.Quote(requested.ROS2))
		}
	}
	return absent
}

// matchUnhealthySource finds an unhealthy source of the given kind that the
// selector names, so a refusal can quote the reason the source reported.
func matchUnhealthySource(all []Source, kind, selector string) (Source, bool) {
	selector = strings.TrimSpace(selector)
	for _, source := range all {
		if source.Kind != kind || source.Healthy {
			continue
		}
		if source.ID == selector || strings.EqualFold(source.ID, selector) || slices.Contains(source.Aliases, selector) {
			return source, true
		}
		if selector != "" && strings.Contains(strings.ToLower(source.Detail), strings.ToLower(selector)) {
			return source, true
		}
	}
	return Source{}, false
}

func resolveCameraSelector(all []Source, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	aliases := []string{selector}
	if strings.HasPrefix(selector, "/dev/video") {
		aliases = append(aliases, "v4l2:"+selector)
	}
	var healthy []Source
	for _, source := range all {
		if source.Kind != "camera" || !source.Healthy {
			continue
		}
		if !RecordedByDefault(source) {
			// A pairing-owner source requires its exact, case-sensitive ID.
			if source.ID == selector {
				return source.ID, nil
			}
			continue
		}
		healthy = append(healthy, source)
		for _, alias := range aliases {
			if source.ID == alias || strings.EqualFold(source.ID, alias) {
				return source.ID, nil
			}
		}
	}
	if strings.HasPrefix(selector, "unitree:") {
		return "", fmt.Errorf("no healthy camera matches %q", selector)
	}
	var matches []string
	for _, source := range healthy {
		if strings.Contains(strings.ToLower(source.Detail), strings.ToLower(selector)) {
			matches = append(matches, source.ID)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("camera selector %q is ambiguous: %s", selector, strings.Join(matches, ", "))
	}
	if len(healthy) == 1 && (selector == "front" || selector == "default") {
		return healthy[0].ID, nil
	}
	return "", fmt.Errorf("no healthy camera matches %q", selector)
}

// resolveKindSelector maps a campaign selector onto a healthy source of the
// given kind by exact ID, then by one of the source's Aliases (a microphone's
// old-style "audio:<n>" ID), then by a case-insensitive substring of the source
// detail, and finally accepts "default" when exactly one healthy source of the
// kind exists. It mirrors resolveCameraSelector for non-camera kinds such as
// audio, which have no /dev alias.
func resolveKindSelector(all []Source, kind, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	var healthy []Source
	for _, source := range all {
		if source.Kind != kind || !source.Healthy {
			continue
		}
		healthy = append(healthy, source)
		if source.ID == selector || strings.EqualFold(source.ID, selector) {
			return source.ID, nil
		}
	}
	// After every exact ID, so an alias can never shadow a source's own ID.
	for _, source := range healthy {
		if slices.Contains(source.Aliases, selector) {
			return source.ID, nil
		}
	}
	var matches []string
	for _, source := range healthy {
		if selector != "" && strings.Contains(strings.ToLower(source.Detail), strings.ToLower(selector)) {
			matches = append(matches, source.ID)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("%s selector %q is ambiguous: %s", kind, selector, strings.Join(matches, ", "))
	}
	if len(healthy) == 1 && (selector == "default" || selector == "front") {
		return healthy[0].ID, nil
	}
	return "", fmt.Errorf("no healthy %s matches %q", kind, selector)
}

func (c Campaign) Match(record ApplicationRecord) (string, string, bool) {
	if c.Go2LiveOnly {
		return "", "", false
	}
	for _, trigger := range c.Capture.Triggers {
		if trigger.Event != "" && record.Type == "event" && record.Name == trigger.Event {
			return "event:" + trigger.Event, "event=" + trigger.Event, true
		}
		if trigger.ModelUncertainty != "" && record.Type == "prediction" {
			value, ok := uncertaintyValue(record)
			if !ok {
				continue
			}
			bounds, err := parseUncertaintyTrigger(trigger.ModelUncertainty)
			if err != nil {
				continue
			}
			if uncertaintyWithin(value, bounds) {
				return fmt.Sprintf("model_uncertainty:%g", value), "model.uncertainty " + trigger.ModelUncertainty, true
			}
		}
	}
	return "", "", false
}

func uncertaintyValue(record ApplicationRecord) (float64, bool) {
	if raw, ok := record.Attributes["uncertainty"]; ok {
		if value, ok := numericValue(raw); ok {
			return value, true
		}
	}
	return numericValue(record.Value)
}

func numericValue(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		value, err := typed.Float64()
		return value, err == nil
	default:
		return 0, false
	}
}

// uncertaintyBound is one comparison of a model.uncertainty trigger.
type uncertaintyBound struct {
	operator string
	value    float64
}

// parseUncertaintyTrigger parses a model.uncertainty trigger expression: one
// comparison such as "> 0.65", or a range of two comparisons joined by the
// word "and", such as ">= 0.45 and <= 0.65". A range pairs a lower bound
// (> or >=) with an upper bound (< or <=), and both must hold to match.
func parseUncertaintyTrigger(expression string) ([]uncertaintyBound, error) {
	var parts [][]string
	current := []string{}
	for _, word := range strings.Fields(expression) {
		if word == "and" {
			parts = append(parts, current)
			current = []string{}
			continue
		}
		current = append(current, word)
	}
	parts = append(parts, current)
	if len(parts) > 2 || slices.ContainsFunc(parts, func(part []string) bool { return len(part) == 0 }) {
		return nil, errors.New("model.uncertainty must be one comparison, or two joined by \"and\" such as \">= 0.45 and <= 0.65\"")
	}
	bounds := make([]uncertaintyBound, 0, len(parts))
	for _, part := range parts {
		operator, value, err := parseThreshold("model.uncertainty", strings.Join(part, " "))
		if err != nil {
			return nil, err
		}
		bounds = append(bounds, uncertaintyBound{operator: operator, value: value})
	}
	if len(bounds) == 2 {
		lower, upper := bounds[0], bounds[1]
		if isUpperBound(lower.operator) {
			lower, upper = upper, lower
		}
		if !isLowerBound(lower.operator) || !isUpperBound(upper.operator) {
			return nil, errors.New("model.uncertainty range must pair a lower bound (> or >=) with an upper bound (< or <=)")
		}
		if lower.value > upper.value {
			return nil, errors.New("model.uncertainty range lower bound must not exceed its upper bound")
		}
		if lower.value == upper.value && (lower.operator == ">" || upper.operator == "<") {
			return nil, errors.New("model.uncertainty range is empty: no value is both above its lower bound and below its upper bound")
		}
	}
	return bounds, nil
}

func isLowerBound(operator string) bool { return operator == ">" || operator == ">=" }

func isUpperBound(operator string) bool { return operator == "<" || operator == "<=" }

// uncertaintyWithin reports whether value satisfies every bound.
func uncertaintyWithin(value float64, bounds []uncertaintyBound) bool {
	for _, bound := range bounds {
		if !compareThreshold(value, bound.operator, bound.value) {
			return false
		}
	}
	return len(bounds) > 0
}

// parseThreshold parses an "<operator> <number>" expression for the named
// field. Value ranges are field dependent: model.uncertainty is a probability
// clamped to 0..1, while fields such as an audio level_db are legitimately
// negative and carry no fixed range.
func parseThreshold(field, expression string) (string, float64, error) {
	expression = strings.TrimSpace(expression)
	for _, operator := range []string{"<=", ">=", "==", "<", ">"} {
		if strings.HasPrefix(expression, operator) {
			value, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(expression, operator)), 64)
			if err != nil {
				return "", 0, fmt.Errorf("%s must compare with a number", field)
			}
			// strconv accepts NaN and infinities; a NaN threshold never fires
			// and an infinite one always or never fires. Reject both.
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return "", 0, fmt.Errorf("%s must compare with a finite number", field)
			}
			if field == "model.uncertainty" && (value < 0 || value > 1) {
				return "", 0, errors.New("model.uncertainty must compare with a number from 0 through 1")
			}
			return operator, value, nil
		}
	}
	return "", 0, fmt.Errorf("%s must begin with <, <=, ==, >=, or >", field)
}

// ParseFieldThreshold exposes the campaign threshold grammar to capture
// adapters in other packages, for example the audio adapter's "level_db"
// trigger. It returns the field name, comparison operator, and numeric value.
func ParseFieldThreshold(expression string) (string, string, float64, error) {
	return parseFieldThreshold(expression)
}

// CompareThreshold applies a parsed threshold operator to a measured value.
func CompareThreshold(value float64, operator string, threshold float64) bool {
	return compareThreshold(value, operator, threshold)
}

// parseFieldThreshold parses a "<field> <operator> <number>" expression such
// as "model.uncertainty > 0.9" or "level_db > -20".
func parseFieldThreshold(expression string) (string, string, float64, error) {
	expression = strings.TrimSpace(expression)
	split := strings.IndexAny(expression, "<>=")
	if split <= 0 {
		return "", "", 0, errors.New("threshold trigger must have the form \"<field> <operator> <number>\", for example \"model.uncertainty > 0.9\"")
	}
	field := strings.TrimSpace(expression[:split])
	for _, r := range field {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_') {
			return "", "", 0, fmt.Errorf("threshold trigger field %q must use only letters, numbers, '.' or '_'", field)
		}
	}
	operator, value, err := parseThreshold(field, expression[split:])
	if err != nil {
		return "", "", 0, err
	}
	return field, operator, value, nil
}

// validCaptureModes lists the campaign schema's per-source capture modes. The
// schema accepts them all; DeployCampaign reports which ones the installed
// adapters do not implement yet.
var validCaptureModes = []string{"continuous", "snapshot", "fragment", "threshold"}

// implementedCaptureModes is what capture adapters actually honor today, by
// campaign source kind. The camera adapter implements snapshot capture and the
// audio adapter implements threshold capture; the ROS 2 and telemetry paths
// still record continuously regardless of mode, so other modes deploy-warn for
// them.
var implementedCaptureModes = map[string]map[string]bool{
	"camera":    {"continuous": true, "snapshot": true},
	"audio":     {"continuous": true, "threshold": true},
	"ros2":      {"continuous": true},
	"telemetry": {"continuous": true},
}

func validateSourceCapture(source CampaignSource) error {
	capture := source.Capture
	if capture == nil {
		return nil
	}
	mode := capture.EffectiveMode()
	type field struct {
		name  string
		set   bool
		modes []string
	}
	fields := []field{
		{"interval", capture.Interval != "", []string{"snapshot"}},
		{"rate", capture.Rate != 0, []string{"continuous"}},
		{"pre", capture.Pre != "", []string{"fragment"}},
		{"post", capture.Post != "", []string{"fragment"}},
		{"trigger", capture.Trigger != "", []string{"threshold"}},
		{"fragment", capture.Fragment != "", []string{"threshold"}},
	}
	valid := false
	for _, candidate := range validCaptureModes {
		valid = valid || candidate == mode
	}
	if !valid {
		return fmt.Errorf("mode must be one of %s", strings.Join(validCaptureModes, ", "))
	}
	for _, f := range fields {
		if !f.set {
			continue
		}
		allowed := false
		for _, m := range f.modes {
			allowed = allowed || m == mode
		}
		if !allowed {
			return fmt.Errorf("%s applies only to %s mode, not %s mode", f.name, strings.Join(f.modes, "/"), mode)
		}
	}
	switch mode {
	case "continuous":
		if capture.Rate < 0 {
			return errors.New("rate must be a positive capture frequency in hertz")
		}
	case "snapshot":
		interval, err := time.ParseDuration(capture.Interval)
		if capture.Interval == "" || err != nil || interval <= 0 {
			return errors.New("snapshot mode requires a positive interval duration")
		}
	case "fragment":
		if capture.Pre == "" && capture.Post == "" {
			return errors.New("fragment mode requires pre and/or post durations")
		}
		for name, raw := range map[string]string{"pre": capture.Pre, "post": capture.Post} {
			if raw == "" {
				continue
			}
			if d, err := time.ParseDuration(raw); err != nil || d < 0 {
				return fmt.Errorf("%s must be a non-negative duration", name)
			}
		}
	case "threshold":
		if capture.Trigger == "" {
			return errors.New("threshold mode requires a trigger expression")
		}
		if _, _, _, err := parseFieldThreshold(capture.Trigger); err != nil {
			return fmt.Errorf("trigger: %w", err)
		}
		if capture.Fragment != "" {
			if d, err := time.ParseDuration(capture.Fragment); err != nil || d <= 0 {
				return errors.New("fragment must be a positive duration")
			}
		}
	}
	if capture.MaxResolution != "" {
		if source.Camera == "" {
			return errors.New("max_resolution applies only to camera sources")
		}
		if err := validateResolution(capture.MaxResolution); err != nil {
			return err
		}
	}
	if capture.Store != "" && source.ROS2 != "" {
		if !slices.Contains(validSensorCaptureStores, capture.Store) {
			return fmt.Errorf("store on a sensor source must be one of %s; %s and %s apply only to camera sources", strings.Join(validSensorCaptureStores, ", "), CaptureStoreVideo, CaptureStoreFrames)
		}
	} else if capture.Store != "" {
		if source.Camera == "" {
			return errors.New("store applies only to camera and sensor sources")
		}
		if capture.Store == CaptureStoreData || capture.Store == CaptureStorePicture {
			return fmt.Errorf("store: %s applies only to sensor sources; a camera stores one of %s", capture.Store, strings.Join(validCaptureStores, ", "))
		}
		if mode == "snapshot" {
			return errors.New("store applies only to continuous capture; snapshot mode always stores single frames")
		}
		if !slices.Contains(validCaptureStores, capture.Store) {
			return fmt.Errorf("store must be one of %s", strings.Join(validCaptureStores, ", "))
		}
	}
	if capture.DetectionsOnly() && (mode != "continuous" || capture.Preset != "" || capture.MaxResolution != "" || capture.Rate != 0) {
		return errors.New("store: detections requires continuous capture without video settings; set the model rate with inference.rate")
	}
	if capture.Preset != "" {
		if source.Camera == "" {
			return errors.New("preset applies only to camera sources")
		}
		if mode == "snapshot" {
			return errors.New("preset applies only to continuous capture, not snapshot mode")
		}
		if !capture.StoresVideo() {
			return fmt.Errorf("preset applies only to a source that stores video; store: %s stores the camera's own frames", capture.Store)
		}
		if capture.EncodePreset() == appconfig.EncodePresetUnset {
			return fmt.Errorf("preset must be one of %s", strings.Join(appconfig.EncodePresets, ", "))
		}
	}
	return nil
}

func validateResolution(resolution string) error {
	width, height, found := strings.Cut(resolution, "x")
	w, errW := strconv.Atoi(width)
	h, errH := strconv.Atoi(height)
	if !found || errW != nil || errH != nil || w <= 0 || h <= 0 {
		return fmt.Errorf("max_resolution %q must be WxH, for example 1280x720", resolution)
	}
	return nil
}

// parseByteSize parses a byte count. Plain integers are bytes; decimal (KB,
// MB, GB, TB) and binary (KiB, MiB, GiB, TiB) suffixes follow the convention
// used elsewhere in this repository.
func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	cut := len(s)
	for cut > 0 {
		r := s[cut-1]
		if r >= '0' && r <= '9' || r == '.' {
			break
		}
		cut--
	}
	number := strings.TrimSpace(s[:cut])
	unit := strings.TrimSpace(s[cut:])
	value, err := strconv.ParseFloat(number, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%q is not a byte size; use bytes or a unit such as 500MB or 10GiB", raw)
	}
	multiplier := float64(1)
	switch strings.ToLower(unit) {
	case "", "b":
	case "kb":
		multiplier = 1e3
	case "kib":
		multiplier = 1 << 10
	case "mb":
		multiplier = 1e6
	case "mib":
		multiplier = 1 << 20
	case "gb":
		multiplier = 1e9
	case "gib":
		multiplier = 1 << 30
	case "tb":
		multiplier = 1e12
	case "tib":
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("%q is not a byte size; use bytes or a unit such as 500MB or 10GiB", raw)
	}
	total := value * multiplier
	if total <= 0 {
		return 0, fmt.Errorf("%q must be a positive byte size", raw)
	}
	// Converting a float beyond int64 range is implementation-defined in Go;
	// reject instead of storing a garbage (possibly negative) byte count.
	if total >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%q is too large for a byte size", raw)
	}
	return int64(total), nil
}

// parseByteRate parses a bytes-per-second rate such as "5MB/s", "5MB", or a
// plain integer byte count per second.
func parseByteRate(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "/s")
	return parseByteSize(s)
}

// UploadMaxRateBytes returns the validated upload bandwidth cap in bytes per
// second, or 0 when unlimited.
func (c Campaign) UploadMaxRateBytes() int64 {
	if c.Upload.MaxRate == "" {
		return 0
	}
	rate, _ := parseByteRate(c.Upload.MaxRate)
	return rate
}

// LocalQuotaBytes returns the validated on-device retention quota in bytes,
// or 0 when the device-wide default applies.
func (c Campaign) LocalQuotaBytes() int64 {
	if c.Retention.LocalQuota == "" {
		return 0
	}
	quota, _ := parseByteSize(c.Retention.LocalQuota)
	return quota
}

func compareThreshold(value float64, operator string, threshold float64) bool {
	switch operator {
	case "<":
		return value < threshold
	case "<=":
		return value <= threshold
	case "==":
		return value == threshold
	case ">=":
		return value >= threshold
	case ">":
		return value > threshold
	default:
		return false
	}
}
