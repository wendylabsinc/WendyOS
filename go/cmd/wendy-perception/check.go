package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
)

func checkService(base, token string, out io.Writer) error {
	client := &http.Client{Timeout: 10 * time.Second}
	request := func(method, path string, input, output any) error {
		var body io.Reader
		if input != nil {
			b, err := json.Marshal(input)
			if err != nil {
				return err
			}
			body = bytes.NewReader(b)
		}
		r, err := http.NewRequest(method, strings.TrimRight(base, "/")+path, body)
		if err != nil {
			return err
		}
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(r)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
			return fmt.Errorf("%s %s: %s %s", method, path, response.Status, b)
		}
		if output != nil {
			return json.NewDecoder(response.Body).Decode(output)
		}
		return nil
	}
	var health struct {
		Service string `json:"service"`
	}
	if err := request("GET", "/healthz", nil, &health); err != nil {
		return err
	}
	if health.Service != "wendy-perception" {
		return fmt.Errorf("wrong service %q", health.Service)
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	run := hex.EncodeToString(nonce[:])
	entity := "verification-" + run
	clockError := 0.0
	sample := func(source, property string, n int, value perception.Value) perception.Observation {
		return perception.Observation{Version: 1, ID: fmt.Sprintf("%s-%s-%d", run, source, n), Channel: perception.Channel{Source: "verification/" + source, Entity: entity, Property: property, Origin: "simulated"}, Value: value, At: time.Now().UTC(), ClockDomain: "UTC/test-driver", ClockErrorMS: &clockError, Epoch: run, Sequence: uint64(n + 1), ValidForMS: 1000, Quality: "good"}
	}
	target := sample("thermometer", "temperature", 0, perception.Number(25))
	trigger := sample("hvac", "cooling", 0, perception.Boolean(true))
	rule := perception.Expectation{ID: "cooling-" + run, Trigger: trigger.Channel, When: perception.Boolean(true), Target: target.Channel, Direction: "decrease", MinDelta: 1, WithinMS: 1200, AllowedLatenessMS: 300}
	if err := request("PUT", "/v1/expectation", rule, nil); err != nil {
		return err
	}
	var receipt struct {
		Recording  perception.RecordingReceipt `json:"recording"`
		Perception perception.Result           `json:"perception"`
	}
	if err := request("POST", "/v1/observations", target, &receipt); err != nil {
		return err
	}
	if receipt.Recording.State != "COMMITTED" || receipt.Perception.Disposition != "committed" {
		return fmt.Errorf("missing durable commit: %+v", receipt)
	}
	firstRecord := receipt.Recording.RecordID
	if err := request("POST", "/v1/observations", target, &receipt); err != nil {
		return err
	}
	if receipt.Recording.State != "DUPLICATE" || receipt.Perception.Disposition != "duplicate" {
		return fmt.Errorf("retry was not idempotent: %+v", receipt)
	}
	if err := request("POST", "/v1/observations", trigger, nil); err != nil {
		return err
	}
	for i := 1; i <= 10; i++ {
		time.Sleep(200 * time.Millisecond)
		for _, o := range []perception.Observation{sample("thermometer", "temperature", i, perception.Number(25)), sample("hvac", "cooling", i, perception.Boolean(true))} {
			if err := request("POST", "/v1/observations", o, nil); err != nil {
				return err
			}
		}
	}
	var expectations struct {
		Rows []perception.ExpectationState `json:"expectations"`
	}
	if err := request("GET", "/v1/expectations", nil, &expectations); err != nil {
		return err
	}
	matched := false
	for _, row := range expectations.Rows {
		if row.Rule.ID == rule.ID {
			if row.Status != "overdue" {
				return fmt.Errorf("missing expected-change finding: %+v", row)
			}
			matched = true
		}
	}
	if !matched {
		return fmt.Errorf("expectation %s missing", rule.ID)
	}
	var states struct {
		Rows []perception.State `json:"states"`
	}
	if err := request("GET", "/v1/state?entity="+entity, nil, &states); err != nil {
		return err
	}
	if len(states.Rows) != 2 {
		return fmt.Errorf("expected 2 channels, got %d", len(states.Rows))
	}
	for _, state := range states.Rows {
		if state.StableSamples < 10 || state.Status != "observed" {
			return fmt.Errorf("stable coverage missing: %+v", state)
		}
	}
	time.Sleep(1300 * time.Millisecond)
	if err := request("GET", "/v1/state?entity="+entity, nil, &states); err != nil {
		return err
	}
	for _, state := range states.Rows {
		if state.Status != "stale" {
			return fmt.Errorf("stopped source stayed fresh: %+v", state)
		}
	}
	learning := perception.LearningRequest{ID: "learn-" + run, At: time.Now().UTC(), Channel: target.Channel, Action: "normal", ObservationIDs: []string{target.ID}}
	var baseline perception.Baseline
	if err := request("POST", "/v1/learning", learning, &baseline); err != nil {
		return err
	}
	if baseline.Count != 1 || baseline.Mean != 25 || baseline.Revision != 1 {
		return fmt.Errorf("learning failed: %+v", baseline)
	}
	if err := request("POST", "/v1/learning", learning, &baseline); err != nil {
		return err
	}
	if baseline.Count != 1 || baseline.Revision != 1 {
		return fmt.Errorf("learning retry trained twice")
	}
	learning.ID, learning.Action, learning.ExpectedRevision, learning.ObservationIDs = "undo-"+run, "undo", 1, nil
	if err := request("POST", "/v1/learning", learning, &baseline); err != nil {
		return err
	}
	if baseline.Count != 0 || baseline.Revision != 2 {
		return fmt.Errorf("learning undo failed: %+v", baseline)
	}
	return json.NewEncoder(out).Encode(map[string]any{"passed": true, "origin": "simulated", "run": run, "entity": entity, "data_record_id": firstRecord, "checks": []string{"Wendy Data durable commit", "duplicate acknowledgement", "stable intervals", "expected cooling response missing", "source freshness expiry", "durable learning and undo"}})
}
