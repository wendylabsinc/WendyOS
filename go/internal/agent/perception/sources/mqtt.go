package sources

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
)

type Measurement struct {
	ID       string           `json:"id"`
	At       time.Time        `json:"at"`
	Epoch    string           `json:"epoch"`
	Sequence uint64           `json:"sequence"`
	Value    perception.Value `json:"value"`
	Unit     string           `json:"unit,omitempty"`
	Quality  string           `json:"quality"`
	Context  string           `json:"context,omitempty"`
}

func (m Mapping) MQTTObservation(payload []byte) (perception.Observation, error) {
	if len(payload) > 32768 {
		return perception.Observation{}, errors.New("MQTT measurement exceeds 32 KiB")
	}
	var measurement Measurement
	d := json.NewDecoder(strings.NewReader(string(payload)))
	d.DisallowUnknownFields()
	if err := d.Decode(&measurement); err != nil {
		return perception.Observation{}, err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return perception.Observation{}, errors.New("MQTT payload must contain one measurement")
	}
	// Retained messages keep their acquisition timestamp. Neither connection
	// time nor the broker's delivery time makes an old reading current.
	unit := measurement.Unit
	if m.Unit != "" {
		if unit != "" && unit != m.Unit {
			return perception.Observation{}, errors.New("MQTT measurement unit differs from mapping")
		}
		unit = m.Unit
	}
	o := perception.Observation{Version: 1, ID: measurement.ID, Channel: m.Channel, Value: measurement.Value, Unit: unit, At: measurement.At, ClockDomain: "MQTT_SOURCE_UTC", ClockErrorMS: m.ClockErrorMS, Epoch: measurement.Epoch, Sequence: measurement.Sequence, ValidForMS: m.ValidForMS, Quality: measurement.Quality, Context: measurement.Context}
	if o.Quality == "good" && (m.Type == "number" && o.Value.Number == nil || m.Type == "bool" && o.Value.Bool == nil || m.Type == "text" && o.Value.Text == nil) {
		return o, errors.New("MQTT value does not match configured type")
	}
	return o, o.Validate()
}

func (r *Runner) runMQTT(ctx context.Context, cfg MQTT) {
	queue := make(chan mqtt.Message, 64)
	mappings := map[string]Mapping{}
	topics := map[string]byte{}
	for _, m := range cfg.Mappings {
		mappings[m.Remote] = m
		topics[m.Remote] = 1
	}
	options := mqtt.NewClientOptions().AddBroker(cfg.Broker).SetClientID(cfg.ClientID).SetCleanSession(false).SetResumeSubs(true).SetAutoReconnect(true).SetAutoAckDisabled(true).SetConnectTimeout(5 * time.Second).SetKeepAlive(15 * time.Second).SetMaxReconnectInterval(15 * time.Second)
	if cfg.UsernameEnv != "" {
		options.SetUsername(r.Env(cfg.UsernameEnv))
	}
	if cfg.PasswordEnv != "" {
		options.SetPassword(r.Env(cfg.PasswordEnv))
	}
	options.SetDefaultPublishHandler(func(_ mqtt.Client, message mqtt.Message) {
		if len(message.Payload()) > 32768 {
			r.failure(cfg.ID, "MQTT payload exceeds 32 KiB")
			message.Ack()
			return
		}
		select {
		case queue <- message:
		case <-ctx.Done():
			// Leave the message unacknowledged for the persistent session.
		}
	})
	options.SetConnectionLostHandler(func(_ mqtt.Client, _ error) { r.failure(cfg.ID, "MQTT connection lost") })
	options.SetOnConnectHandler(func(client mqtt.Client) {
		token := client.SubscribeMultiple(topics, nil)
		select {
		case <-ctx.Done():
			return
		case <-token.Done():
		}
		if err := token.Error(); err != nil {
			r.failure(cfg.ID, "MQTT subscription failed")
			return
		}
		r.update(cfg.ID, func(s *Status) { s.State = "connected"; s.Error = "" })
	})
	client := mqtt.NewClient(options)
	defer client.Disconnect(250)
	for {
		token := client.Connect()
		select {
		case <-ctx.Done():
			return
		case <-token.Done():
		}
		if err := token.Error(); err == nil {
			break
		}
		r.failure(cfg.ID, "MQTT connection failed")
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-queue:
			mapping, ok := mappings[message.Topic()]
			if !ok {
				r.failure(cfg.ID, "MQTT topic has no exact mapping")
				message.Ack()
				continue
			}
			o, err := mapping.MQTTObservation(message.Payload())
			if err != nil {
				r.failure(cfg.ID, err.Error())
				message.Ack()
				continue
			}
			if o.At.After(time.Now().Add(time.Second)) {
				r.failure(cfg.ID, "MQTT acquisition time is in the future")
				message.Ack()
				continue
			}
			if err := r.deliver(ctx, cfg.ID, o); err != nil {
				return
			}
			message.Ack()
		}
	}
}
