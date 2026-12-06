package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
)

func mapping() Mapping {
	errorMS := 10.0
	return Mapping{Remote: "sensor.temperature", Channel: perception.Channel{Source: "ha/temperature", Entity: "room", Property: "temperature", Origin: "simulated"}, Type: "number", Unit: "Cel", ValidForMS: 2000, ClockErrorMS: &errorMS}
}

func TestMemoryOverridesKeepDefaultsAndRejectUnknownFields(t *testing.T) {
	c, err := Parse(strings.NewReader(`{"version":1,"memory":{"retention_days":7}}`))
	if err != nil || c.Memory == nil || c.Memory.RetentionDays != 7 || c.Memory.MaxEntries != perception.DefaultMemoryConfig().MaxEntries {
		t.Fatalf("partial memory settings lost defaults: %+v %v", c, err)
	}
	if _, err := Parse(strings.NewReader(`{"version":1,"memory":{"unknown":7}}`)); err == nil {
		t.Fatal("unknown memory field accepted")
	}
}

func TestHomeAssistantPreservesReportedTimeAndUnavailable(t *testing.T) {
	m := mapping()
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	state := HAState{EntityID: m.Remote, State: "21.5", LastReported: at, LastUpdated: at.Add(-time.Hour)}
	o, err := m.HomeObservation(state, "epoch", 1)
	if err != nil || !o.At.Equal(at) || o.Value.Number == nil || *o.Value.Number != 21.5 {
		t.Fatalf("observation %+v, error %v", o, err)
	}
	state.State = "unavailable"
	o, err = m.HomeObservation(state, "epoch", 2)
	if err != nil || o.Quality != "unavailable" {
		t.Fatalf("unavailable became a measurement: %+v %v", o, err)
	}
	state.State = "21.5"
	state.Attributes = map[string]any{"unit_of_measurement": "°F"}
	if _, err = m.HomeObservation(state, "epoch", 3); err == nil {
		t.Fatal("Fahrenheit was silently labeled Celsius")
	}
	state.State = "21.5"
	state.LastReported = time.Time{}
	state.LastUpdated = time.Time{}
	if _, err = m.HomeObservation(state, "epoch", 3); err == nil {
		t.Fatal("receipt time substituted for missing sensor timestamp")
	}
}

func TestHomeAssistantPollingDoesNotRefreshCachedState(t *testing.T) {
	m := mapping()
	at := time.Now().UTC()
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" || r.URL.Path != "/api/states/sensor.temperature" {
			t.Error("wrong Home Assistant request")
		}
		polls.Add(1)
		_ = json.NewEncoder(w).Encode(HAState{EntityID: m.Remote, State: "21.5", LastReported: at})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 850*time.Millisecond)
	defer cancel()
	var mu sync.Mutex
	var observations []perception.Observation
	runner := Runner{Config: Config{Version: 1, HomeAssistant: []HomeAssistant{{ID: "ha", URL: server.URL, TokenEnv: "HA_TOKEN", PollMS: 250, Mappings: []Mapping{m}}}}, Env: func(string) string { return "test-secret" }, Accept: func(_ context.Context, o perception.Observation) error {
		mu.Lock()
		defer mu.Unlock()
		observations = append(observations, o)
		return nil
	}}
	if err := runner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if polls.Load() < 3 || len(observations) != 1 || !observations[0].At.Equal(at) {
		t.Fatalf("polls %d, observations %+v", polls.Load(), observations)
	}
}

func TestMQTTRejectsMissingTimestampAndWrongUnits(t *testing.T) {
	m := mapping()
	m.Remote = "home/temperature"
	measurement := Measurement{ID: "reading-1", At: time.Now().Add(-time.Hour), Epoch: "sensor-boot", Sequence: 1, Value: perception.Number(20), Unit: "Cel", Quality: "good"}
	packet, _ := json.Marshal(measurement)
	o, err := m.MQTTObservation(packet)
	if err != nil || !o.At.Equal(measurement.At) {
		t.Fatalf("retained MQTT timestamp changed: %+v %v", o, err)
	}
	if (perception.State{Observation: o}).Fresh(time.Now()) {
		t.Fatal("old retained MQTT value became fresh")
	}
	measurement.At = time.Time{}
	packet, _ = json.Marshal(measurement)
	if _, err := m.MQTTObservation(packet); err == nil {
		t.Fatal("missing acquisition time accepted")
	}
	measurement.At = time.Now()
	measurement.Unit = "F"
	packet, _ = json.Marshal(measurement)
	if _, err := m.MQTTObservation(packet); err == nil {
		t.Fatal("unit silently changed")
	}
}

func TestConfigurationRejectsAmbiguousAndCredentialBearingSources(t *testing.T) {
	m := mapping()
	cfg := Config{Version: 1, HomeAssistant: []HomeAssistant{{ID: "ha", URL: "http://localhost:8123", TokenEnv: "HA_TOKEN", PollMS: 1000, Mappings: []Mapping{m}}}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.HomeAssistant[0].URL = "http://user:secret@localhost:8123"
	if err := cfg.Validate(); err == nil {
		t.Fatal("embedded credentials accepted")
	}
	cfg.HomeAssistant[0].URL = "http://localhost:8123"
	cfg.HomeAssistant[0].Mappings = append(cfg.HomeAssistant[0].Mappings, m)
	if err := cfg.Validate(); err == nil {
		t.Fatal("duplicate channel accepted")
	}
	if _, err := Parse(strings.NewReader(`{"version":1,"unknown":true}`)); err == nil {
		t.Fatal("unknown config accepted")
	}
}

func TestMQTTBrokerIntegration(t *testing.T) {
	broker := os.Getenv("WENDY_PERCEPTION_MQTT_TEST_BROKER")
	if broker == "" {
		t.Skip("no live test broker supplied")
	}
	run := fmt.Sprintf("perception-%d", time.Now().UnixNano())
	m := mapping()
	m.Remote = "test/" + run
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	received := make(chan perception.Observation, 4)
	runner := Runner{Config: Config{Version: 1, MQTT: []MQTT{{ID: "mqtt", Broker: broker, ClientID: run + "-subscriber", Mappings: []Mapping{m}}}}, Env: os.Getenv, Accept: func(ctx context.Context, o perception.Observation) error {
		select {
		case received <- o:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	options := mqtt.NewClientOptions().AddBroker(broker).SetClientID(run + "-publisher").SetConnectTimeout(3 * time.Second)
	publisher := mqtt.NewClient(options)
	defer publisher.Disconnect(250)
	token := publisher.Connect()
	if !token.WaitTimeout(4 * time.Second) {
		t.Fatal("publisher connect timeout")
	}
	if err := token.Error(); err != nil {
		t.Fatal(err)
	}
	measurement := Measurement{ID: run, At: time.Now().UTC(), Epoch: run, Sequence: 1, Value: perception.Number(23), Unit: "Cel", Quality: "good"}
	body, _ := json.Marshal(measurement)
	// Retain the message so a subscription established just after publication
	// still exercises the same timestamp and durable-delivery path.
	token = publisher.Publish(m.Remote, 1, true, body)
	if !token.WaitTimeout(4 * time.Second) {
		t.Fatal("publish timeout")
	}
	if err := token.Error(); err != nil {
		t.Fatal(err)
	}
	select {
	case observation := <-received:
		if observation.ID != run || !observation.At.Equal(measurement.At) || observation.Origin != "simulated" {
			t.Fatalf("incorrect broker observation: %+v", observation)
		}
	case <-ctx.Done():
		t.Fatal("MQTT observation was not delivered")
	}
	token = publisher.Publish(m.Remote, 1, true, nil)
	if !token.WaitTimeout(4 * time.Second) {
		t.Fatal("retained test cleanup timeout")
	}
}

func TestMQTTBackpressureKeepsUnacknowledgedMessages(t *testing.T) {
	broker := os.Getenv("WENDY_PERCEPTION_MQTT_TEST_BROKER")
	if broker == "" {
		t.Skip("no live test broker supplied")
	}
	run := fmt.Sprintf("perception-burst-%d", time.Now().UnixNano())
	m := mapping()
	m.Remote = "test/" + run
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	gate := make(chan struct{})
	received := make(chan string, 128)
	runner := Runner{Config: Config{Version: 1, MQTT: []MQTT{{ID: "mqtt", Broker: broker, ClientID: run + "-subscriber", Mappings: []Mapping{m}}}}, Env: os.Getenv, Accept: func(ctx context.Context, o perception.Observation) error {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		received <- o.ID
		return nil
	}}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		rows := runner.Statuses().([]Status)
		if len(rows) > 0 && rows[0].State == "connected" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("subscriber did not connect")
		case <-time.After(10 * time.Millisecond):
		}
	}
	publisher := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID(run + "-publisher"))
	defer publisher.Disconnect(250)
	wait := func(token mqtt.Token) {
		t.Helper()
		if !token.WaitTimeout(3 * time.Second) {
			t.Fatal("broker timeout")
		}
		if err := token.Error(); err != nil {
			t.Fatal(err)
		}
	}
	wait(publisher.Connect())
	for i := 0; i < 128; i++ {
		body, _ := json.Marshal(Measurement{ID: fmt.Sprint(i), At: time.Now().UTC(), Epoch: run, Sequence: uint64(i + 1), Value: perception.Number(float64(i)), Unit: "Cel", Quality: "good"})
		wait(publisher.Publish(m.Remote, 1, false, body))
	}
	close(gate)
	seen := map[string]bool{}
	for len(seen) < 128 {
		select {
		case id := <-received:
			seen[id] = true
		case <-ctx.Done():
			t.Fatalf("only %d of 128 readings survived backpressure", len(seen))
		}
	}
}
