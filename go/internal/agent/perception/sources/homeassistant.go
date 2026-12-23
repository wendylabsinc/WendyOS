package sources

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
)

type HAState struct {
	EntityID     string         `json:"entity_id"`
	State        string         `json:"state"`
	Attributes   map[string]any `json:"attributes"`
	LastReported time.Time      `json:"last_reported"`
	LastUpdated  time.Time      `json:"last_updated"`
}

func valueOf(raw any, kind string) (perception.Value, error) {
	switch kind {
	case "number":
		switch v := raw.(type) {
		case float64:
			return perception.Number(v), nil
		case json.Number:
			n, err := v.Float64()
			return perception.Number(n), err
		case string:
			n, err := strconv.ParseFloat(v, 64)
			return perception.Number(n), err
		}
	case "bool":
		switch v := raw.(type) {
		case bool:
			return perception.Boolean(v), nil
		case string:
			switch v {
			case "true", "on":
				return perception.Boolean(true), nil
			case "false", "off":
				return perception.Boolean(false), nil
			}
		}
	case "text":
		if v, ok := raw.(string); ok {
			return perception.Text(v), nil
		}
	}
	return perception.Value{}, errors.New("measurement does not match configured type")
}

func (m Mapping) HomeObservation(state HAState, epoch string, sequence uint64) (perception.Observation, error) {
	if state.EntityID != m.Remote {
		return perception.Observation{}, errors.New("Home Assistant returned a different entity")
	}
	at := state.LastReported
	if at.IsZero() {
		at = state.LastUpdated
	}
	if at.IsZero() {
		return perception.Observation{}, errors.New("Home Assistant response has no report timestamp")
	}
	raw := any(state.State)
	quality := "good"
	if state.State == "unavailable" || state.State == "unknown" {
		quality = "unavailable"
		raw = "unavailable"
	} else if m.Attribute != "" {
		var ok bool
		raw, ok = state.Attributes[m.Attribute]
		if !ok {
			return perception.Observation{}, errors.New("Home Assistant attribute is missing")
		}
	}
	var value perception.Value
	var err error
	if quality == "unavailable" {
		value = perception.Text("unavailable")
	} else {
		value, err = valueOf(raw, m.Type)
	}
	if err != nil {
		return perception.Observation{}, err
	}
	unit := m.Unit
	if m.Attribute == "" {
		reported, _ := state.Attributes["unit_of_measurement"].(string)
		reported = canonicalUnit(reported)
		if unit == "" {
			unit = reported
		} else if reported != "" && reported != canonicalUnit(unit) {
			return perception.Observation{}, errors.New("Home Assistant measurement unit differs from mapping")
		}
		unit = canonicalUnit(unit)
	}
	o := perception.Observation{Version: 1, ID: fmt.Sprintf("%s/%d", epoch, sequence), Channel: m.Channel, Value: value, Unit: unit, At: at, ClockDomain: "HOME_ASSISTANT_UTC", ClockErrorMS: m.ClockErrorMS, Epoch: epoch, Sequence: sequence, ValidForMS: m.ValidForMS, Quality: quality}
	return o, o.Validate()
}

func canonicalUnit(unit string) string {
	switch unit {
	case "°C":
		return "Cel"
	case "°F":
		return "[degF]"
	default:
		return unit
	}
}

func (r *Runner) runHomeAssistant(ctx context.Context, cfg HomeAssistant) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("Home Assistant redirects are not followed")
	}}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		r.failure(cfg.ID, "cannot create source epoch")
		return
	}
	epoch := hex.EncodeToString(nonce[:])
	sequence := uint64(0)
	last := map[string][32]byte{}
	ticker := time.NewTicker(time.Duration(cfg.PollMS) * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, mapping := range cfg.Mappings {
			if ctx.Err() != nil {
				return
			}
			token := r.Env(cfg.TokenEnv)
			if token == "" {
				r.failure(cfg.ID, "Home Assistant token environment variable is empty")
				break
			}
			request, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(cfg.URL, "/")+"/api/states/"+mapping.Remote, nil)
			if err != nil {
				r.failure(cfg.ID, "invalid Home Assistant request")
				break
			}
			request.Header.Set("Authorization", "Bearer "+token)
			response, err := client.Do(request)
			if err != nil {
				r.failure(cfg.ID, "Home Assistant connection failed")
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
			response.Body.Close()
			if response.StatusCode != http.StatusOK || readErr != nil || len(body) > 65536 {
				r.failure(cfg.ID, "Home Assistant returned an error or oversized response")
				continue
			}
			var state HAState
			decoder := json.NewDecoder(strings.NewReader(string(body)))
			decoder.UseNumber()
			if err := decoder.Decode(&state); err != nil {
				r.failure(cfg.ID, "Home Assistant returned invalid state JSON")
				continue
			}
			sequence++
			o, err := mapping.HomeObservation(state, epoch, sequence)
			if err != nil {
				r.failure(cfg.ID, err.Error())
				continue
			}
			if o.At.After(time.Now().Add(time.Second)) {
				r.failure(cfg.ID, "Home Assistant acquisition time is in the future")
				continue
			}
			// Re-reading a cached state does not create another sensor sample.
			fingerprint, _ := json.Marshal(struct {
				At            time.Time
				Value         perception.Value
				Unit, Quality string
			}{o.At, o.Value, o.Unit, o.Quality})
			digest := sha256.Sum256(fingerprint)
			if last[mapping.Channel.Key()] == digest {
				continue
			}
			// Retries retain exactly the same ID and bytes after uncertain acks.
			if err := r.deliver(ctx, cfg.ID, o); err != nil {
				return
			}
			last[mapping.Channel.Key()] = digest
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Runner) deliver(ctx context.Context, id string, o perception.Observation) error {
	delay := 250 * time.Millisecond
	for {
		if err := r.Accept(ctx, o); err == nil {
			r.accepted(id)
			return nil
		}
		r.failure(id, "observation was not committed; retrying with the same ID")
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if delay < 4*time.Second {
			delay *= 2
		}
	}
}
