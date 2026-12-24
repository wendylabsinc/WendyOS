package deploy

import (
	"encoding/json"
	"io"
	"time"
)

// Request describes a detached deployment to an already selected target.
// Progress is optional. It may receive writes from several build workers.
type Request struct {
	ProjectPath, BuildType, Product, Service string
	Start, Debug, WaitReady                  bool
	ReadinessTimeout                         time.Duration
	Progress                                 io.Writer
}

// Receipt describes the deployment and readiness results separately.
type Receipt struct {
	Status            string          `json:"status"`
	App               string          `json:"app,omitempty"`
	Readiness         string          `json:"readiness"`
	URL               string          `json:"url,omitempty"`
	Endpoints         json.RawMessage `json:"endpoints,omitempty"`
	ExitCode          *int32          `json:"exit_code,omitempty"`
	TerminationReason string          `json:"termination_reason,omitempty"`
	Message           string          `json:"message,omitempty"`
}
