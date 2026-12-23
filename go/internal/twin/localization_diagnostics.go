package twin

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// One record per observed robot. The search owns the ordered headings.
// Retain the first and latest planner decision on each heading so repeated
// scans while waiting for clearance cannot grow the record without bound.
type localizationDiagnostics struct {
	currentHeading int
	mu             sync.Mutex
	RequestID      string                            `json:"requestId"`
	Frame          string                            `json:"roomFrame"`
	RoomFrames     []string                          `json:"roomFrames,omitempty"`
	Started        time.Time                         `json:"started"`
	State          string                            `json:"state"`
	Message        string                            `json:"message,omitempty"`
	Turns          []twinrobot.SearchTurnMeasurement `json:"turns,omitempty"`
	Headings       []headingDiagnostics              `json:"headings"`
}

type headingDiagnostics struct {
	Registration *registrationDiagnostics     `json:"latestRegistration,omitempty"`
	LandmarkLook *landmarkLookDiagnostics     `json:"landmarkLook,omitempty"`
	Camera       []cameraDiagnostics          `json:"cameraChecks,omitempty"`
	Attempts     int                          `json:"plannerAttempts"`
	First        *twinrobot.ViewpointDecision `json:"firstDecision,omitempty"`
	Latest       *twinrobot.ViewpointDecision `json:"latestRetry,omitempty"`
}

type landmarkLookDiagnostics struct {
	Frame               string  `json:"roomFrame"`
	ObservationRevision uint64  `json:"observationRevision"`
	Degrees             float64 `json:"preferredDegrees"`
	CurrentScore        float64 `json:"currentViewScore"`
	PreferredScore      float64 `json:"preferredViewScore"`
	Error               string  `json:"error,omitempty"`
}

func (d *localizationDiagnostics) recordLandmarkLook(report twinrobot.SiteFusionReport, side int, err error) {
	idx := 1
	if side < 0 {
		idx = 2
	}
	look := &landmarkLookDiagnostics{Frame: report.Frame, ObservationRevision: report.ObservationRevision,
		Degrees: float64(side) * 360 / twinrobot.LocalizationTurnCount, CurrentScore: report.LookScores[0], PreferredScore: report.LookScores[idx]}
	if err != nil {
		look.Error = err.Error()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.heading().LandmarkLook = look
}

type registrationDiagnostics struct {
	ObservationRevision uint64 `json:"observationRevision"`
	Accepted            int    `json:"acceptedSurfaces"`
	Rejected            int    `json:"rejectedSurfaces"`
	Candidates          int    `json:"candidates"`
	Directions          []int  `json:"wallDirectionsPerFit"`
	Message             string `json:"message"`
}

type cameraDiagnostics struct {
	State   string      `json:"state"`
	Message string      `json:"message"`
	Frames  []cameraFit `json:"frames,omitempty"`
}

type cameraFit struct {
	Captured     time.Time `json:"captured"`
	Matches      int32     `json:"matches"`
	Inliers      int32     `json:"inliers"`
	Reason       int32     `json:"solverReason"`
	Verification bool      `json:"verification"`
}

func (d *localizationDiagnostics) selectHeading(index int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if index == len(d.Headings) {
		d.Headings = append(d.Headings, headingDiagnostics{})
	}
	d.currentHeading = index
}

// Called with d.mu held.
func (d *localizationDiagnostics) heading() *headingDiagnostics {
	return &d.Headings[d.currentHeading]
}

func (s *Server) localizationDiagnostics(w http.ResponseWriter, r *http.Request) {
	serial := r.URL.Query().Get("serial")
	if !unitree.ValidSerial(serial) {
		http.Error(w, "valid robot serial required", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	session := s.observers[serial]
	s.mu.Unlock()
	var record *localizationDiagnostics
	if session != nil {
		session.searchMu.Lock()
		record = session.diagnostics
		session.searchMu.Unlock()
	}
	if record == nil {
		var err error
		record, err = s.Store.savedLocalization(serial)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	// Encode a consistent snapshot without holding the lock during network I/O.
	if record != nil {
		record.mu.Lock()
	}
	data, err := json.Marshal(record)
	if record != nil {
		record.mu.Unlock()
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, json.RawMessage(data), err)
}

func (d *localizationDiagnostics) updateTurns(turns []twinrobot.SearchTurnMeasurement) string {
	d.mu.Lock()
	d.Turns = turns
	d.mu.Unlock()
	if len(turns) == 0 {
		return ""
	}
	t := turns[len(turns)-1]
	delta := "awaiting new odometry"
	if t.MeasuredDegrees != nil {
		delta = fmt.Sprintf("odometry %+.0f°", *t.MeasuredDegrees)
	}
	return fmt.Sprintf(" Last %s turn requested %+.0f° at %+.1f rad/s, %s.", t.Kind, t.RequestedDegrees, t.Rate, delta)
}

func (s *Server) checkpointLocalization(serial string, record *localizationDiagnostics, start bool) {
	if err := s.Store.checkpointLocalization(serial, record, start); err != nil {
		log.Printf("could not save localization diagnostics for %s: %v", serial, err)
	}
}
