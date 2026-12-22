// Package gallery derives recording metadata from stored event evidence.
package gallery

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strings"
)

// Metadata describes the recording, including whether the event log was complete.
type Metadata struct {
	MaximumCelsius  *float64 `json:"maximumCelsius,omitempty"`
	NotificationIDs []string `json:"notificationIDs,omitempty"`
	Campaign        string   `json:"campaign,omitempty"`
	Types           []string `json:"types"`
	Labels          []string `json:"labels"`
	Complete        bool     `json:"complete"`
	ContentKinds    []string `json:"contentKinds"`
	HasVisualMedia  bool     `json:"hasVisualMedia"`
}

// Analyze extracts bounded labels, event types and notification identifiers.
// Malformed rows mark the result incomplete without discarding valid evidence.
func Analyze(reason string, events []byte, complete bool) Metadata {
	types, labels := map[string]bool{}, map[string]bool{}
	notificationIDs := map[string]bool{}
	addLabel := func(label string) {
		if label != "" && len(label) <= 256 && len(labels) < 128 {
			labels[label] = true
		}
	}
	if reason == "manual" || strings.HasPrefix(reason, "manual:") {
		types["Manual recording"] = true
	}
	if strings.HasPrefix(reason, "event:") {
		types["Event"] = true
		addLabel(strings.TrimPrefix(reason, "event:"))
	}
	scan := bufio.NewScanner(bytes.NewReader(events))
	scan.Buffer(make([]byte, 4096), 2<<20)
	for scan.Scan() {
		var row struct {
			Type       string `json:"type"`
			Name       string `json:"name"`
			Attributes struct {
				NotificationID string   `json:"notification_id"`
				Task           string   `json:"task"`
				Maximum        *float64 `json:"max_celsius"`
				Detections     []struct {
					Label string `json:"label"`
				} `json:"detections"`
				Label  string   `json:"label"`
				Labels []string `json:"labels"`
			} `json:"attributes"`
		}
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			complete = false
			continue
		}
		if row.Type == "event" {
			types["Event"] = true
			addLabel(row.Name)
			if id := row.Attributes.NotificationID; len(id) == 36 && len(notificationIDs) < 256 {
				notificationIDs[id] = true
			}
		}
		if row.Attributes.Maximum != nil {
			types["Thermal"] = true
		}
		if len(row.Attributes.Detections) > 0 {
			if row.Attributes.Task == "image-classification" {
				types["Image classification"] = true
			} else {
				types["Object detection"] = true
			}
		}
		for _, detection := range row.Attributes.Detections {
			addLabel(detection.Label)
		}
		addLabel(row.Attributes.Label)
		for _, label := range row.Attributes.Labels {
			addLabel(label)
		}
	}
	if scan.Err() != nil {
		complete = false
	}
	if len(types) == 0 && complete {
		types["Other recording"] = true
	}
	out := Metadata{Types: []string{}, Labels: []string{}, Complete: complete, MaximumCelsius: ThermalMaximum(events)}
	for kind := range types {
		out.Types = append(out.Types, kind)
	}
	sort.Strings(out.Types)
	for label := range labels {
		out.Labels = append(out.Labels, label)
	}
	sort.Strings(out.Labels)
	for id := range notificationIDs {
		out.NotificationIDs = append(out.NotificationIDs, id)
	}
	sort.Strings(out.NotificationIDs)
	return out
}

// ThermalMaximum returns the largest valid temperature recorded in degrees Celsius.
func ThermalMaximum(payload []byte) *float64 {
	var maximum *float64
	scan := bufio.NewScanner(bytes.NewReader(payload))
	scan.Buffer(make([]byte, 4096), 2<<20)
	for scan.Scan() {
		var event struct {
			Attributes struct {
				Maximum *float64 `json:"max_celsius"`
			} `json:"attributes"`
		}
		if json.Unmarshal(scan.Bytes(), &event) != nil || event.Attributes.Maximum == nil {
			continue
		}
		value := *event.Attributes.Maximum
		if math.IsNaN(value) || math.IsInf(value, 0) || value < -273.15 {
			continue
		}
		if maximum == nil || value > *maximum {
			copy := value
			maximum = &copy
		}
	}
	return maximum
}
