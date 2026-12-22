package validation

import "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

// Options sets the local directory, optional build system and available device evidence.
type Options struct {
	// ProjectPath is the directory containing wendy.json or a Compose file.
	ProjectPath string
	// BuildType overrides automatic detection with docker, compose, swift or python.
	BuildType string
	// Device is an optional snapshot of an agent's capabilities. Check never
	// contacts the agent. Omitting this leaves compatibility unknown.
	Device *agentpb.GetAgentVersionResponse
	// DeviceError is the public reason a device snapshot was unavailable.
	// Check includes it verbatim in the report when Device is nil.
	DeviceError string
}

// Diagnostic describes a problem, its severity and a suggested fix.
type Diagnostic struct {
	Severity string `json:"severity"`
	Field    string `json:"field"`
	Message  string `json:"message"`
	Fix      string `json:"fix"`
}

// Build identifies one resolved service or project build input.
type Build struct {
	Service string `json:"service,omitempty"`
	Type    string `json:"type"`
	File    string `json:"file,omitempty"`
}

// CompatibilityCheck describes one comparison against reported device capabilities.
type CompatibilityCheck struct {
	Field   string `json:"field"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Compatibility summarizes the device checks possible without deploying.
type Compatibility struct {
	Status string               `json:"status"`
	Scope  string               `json:"scope"`
	Checks []CompatibilityCheck `json:"checks"`
}

// Result records resolved inputs and diagnostics, including for invalid projects.
// Valid is false if any diagnostic is an error. Unknown device compatibility
// alone does not invalidate an otherwise valid project. Reports can include
// local paths and should be redacted before forwarding to telemetry.
type Result struct {
	ProjectPath   string        `json:"project_path"`
	AppID         string        `json:"app_id,omitempty"`
	BuildType     string        `json:"build_type,omitempty"`
	Valid         bool          `json:"valid"`
	Diagnostics   []Diagnostic  `json:"diagnostics"`
	Builds        []Build       `json:"builds"`
	Compatibility Compatibility `json:"compatibility"`
}
