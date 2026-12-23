// Package sources adapts equipment measurements without replacing acquisition
// timestamps with poll times or treating cached MQTT messages as fresh readings.
package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"golang.org/x/sync/errgroup"
)

type Mapping struct {
	Remote       string             `json:"remote"`
	Channel      perception.Channel `json:"channel"`
	Attribute    string             `json:"attribute,omitempty"`
	Type         string             `json:"type"`
	Unit         string             `json:"unit,omitempty"`
	ValidForMS   int64              `json:"valid_for_ms"`
	ClockErrorMS *float64           `json:"clock_error_ms,omitempty"`
}

type HomeAssistant struct {
	ID       string    `json:"id"`
	URL      string    `json:"url"`
	TokenEnv string    `json:"token_env"`
	PollMS   int64     `json:"poll_ms"`
	Mappings []Mapping `json:"mappings"`
}

type MQTT struct {
	ID          string    `json:"id"`
	Broker      string    `json:"broker"`
	ClientID    string    `json:"client_id"`
	UsernameEnv string    `json:"username_env,omitempty"`
	PasswordEnv string    `json:"password_env,omitempty"`
	Mappings    []Mapping `json:"mappings"`
}

type Config struct {
	Notifications []perception.NotificationRule `json:"notifications,omitempty"`
	Memory        *perception.MemoryConfig      `json:"memory,omitempty"`
	Version       int                           `json:"version"`
	HomeAssistant []HomeAssistant               `json:"home_assistant,omitempty"`
	MQTT          []MQTT                        `json:"mqtt,omitempty"`
	Policies      []perception.Policy           `json:"policies,omitempty"`
	Expectations  []perception.Expectation      `json:"expectations,omitempty"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var entityID = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+$`)

func Parse(r io.Reader) (Config, error) {
	d := json.NewDecoder(io.LimitReader(r, 1<<20))
	d.DisallowUnknownFields()
	memory := perception.DefaultMemoryConfig()
	config := Config{Memory: &memory}
	if err := d.Decode(&config); err != nil {
		return config, err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return config, errors.New("configuration must be one JSON object")
	}
	return config, config.Validate()
}

func (c Config) Validate() error {
	if len(c.Notifications) > 64 {
		return errors.New("at most 64 notification rules")
	}
	seenNotifications := map[string]bool{}
	for _, rule := range c.Notifications {
		if err := rule.Validate(); err != nil {
			return err
		}
		if seenNotifications[rule.ID] {
			return errors.New("duplicate notification rule")
		}
		seenNotifications[rule.ID] = true
	}
	if c.Memory != nil {
		if err := c.Memory.Validate(); err != nil {
			return err
		}
	}
	if c.Version != 1 || len(c.HomeAssistant)+len(c.MQTT) > 16 || len(c.Policies) > 4096 || len(c.Expectations) > 256 {
		return errors.New("invalid perception configuration version or limits")
	}
	seen := map[string]bool{}
	channels := map[string]bool{}
	checkMappings := func(id string, mappings []Mapping) error {
		if id == "" || len(id) > 128 || seen[id] || len(mappings) == 0 || len(mappings) > 256 {
			return errors.New("source IDs must be unique and each source needs 1..256 mappings")
		}
		seen[id] = true
		remotes := map[string]bool{}
		for _, m := range mappings {
			if m.Remote == "" || len(m.Remote) > 256 || remotes[m.Remote+"/"+m.Attribute] || channels[m.Channel.Key()] || m.ValidForMS < 1 || m.ValidForMS > 86400000 {
				return fmt.Errorf("invalid or duplicate source mapping in %s", id)
			}
			remotes[m.Remote+"/"+m.Attribute] = true
			channels[m.Channel.Key()] = true
			if m.ClockErrorMS != nil && (math.IsNaN(*m.ClockErrorMS) || math.IsInf(*m.ClockErrorMS, 0) || *m.ClockErrorMS < 0 || *m.ClockErrorMS > 86400000) {
				return errors.New("invalid mapping clock error")
			}
			if m.Type != "number" && m.Type != "bool" && m.Type != "text" {
				return errors.New("mapping type must be number, bool or text")
			}
			p := perception.Policy{Channel: m.Channel, CheckEveryMS: 60000, MinNormalSamples: 30, AnomalySigma: 4}
			if err := p.Validate(); err != nil {
				return err
			}
			if m.Channel.Origin != "measured" && m.Channel.Origin != "simulated" && m.Channel.Origin != "replayed" {
				return errors.New("equipment adapter origin must be measured, simulated or replayed")
			}
		}
		return nil
	}
	for _, ha := range c.HomeAssistant {
		u, err := url.Parse(ha.URL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" {
			return errors.New("Home Assistant requires an HTTP(S) URL without embedded credentials")
		}
		if !envName.MatchString(ha.TokenEnv) || ha.PollMS < 250 || ha.PollMS > 3600000 {
			return errors.New("Home Assistant requires a token environment name and poll_ms of 250..3600000")
		}
		if err := checkMappings(ha.ID, ha.Mappings); err != nil {
			return err
		}
		for _, m := range ha.Mappings {
			if !entityID.MatchString(m.Remote) {
				return errors.New("invalid Home Assistant entity ID")
			}
		}
	}
	for _, mqtt := range c.MQTT {
		u, err := url.Parse(mqtt.Broker)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != "tcp" && u.Scheme != "ssl" && u.Scheme != "tls" {
			return errors.New("MQTT requires a tcp, ssl or tls broker URL without embedded credentials")
		}
		if mqtt.ClientID == "" || len(mqtt.ClientID) > 128 {
			return errors.New("MQTT requires a stable client_id")
		}
		for _, name := range []string{mqtt.UsernameEnv, mqtt.PasswordEnv} {
			if name != "" && !envName.MatchString(name) {
				return errors.New("invalid MQTT credential environment name")
			}
		}
		if err := checkMappings(mqtt.ID, mqtt.Mappings); err != nil {
			return err
		}
		for _, m := range mqtt.Mappings {
			if strings.ContainsAny(m.Remote, "+#\x00") {
				return errors.New("MQTT mappings require exact topics without wildcards")
			}
			if m.Attribute != "" {
				return errors.New("MQTT mappings consume the timestamped measurement envelope, not attributes")
			}
		}
	}
	for _, p := range c.Policies {
		if err := p.Validate(); err != nil {
			return err
		}
	}
	for _, r := range c.Expectations {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	return nil
}

type Status struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	LastSuccess time.Time `json:"last_success,omitempty"`
	Samples     uint64    `json:"samples"`
	Failures    uint64    `json:"failures"`
	Dropped     uint64    `json:"dropped"`
	Error       string    `json:"error,omitempty"`
}

type Runner struct {
	Config Config
	Accept func(context.Context, perception.Observation) error
	Env    func(string) string
	mu     sync.Mutex
	status map[string]Status
}

func (r *Runner) Statuses() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := []Status{}
	for _, source := range r.Config.HomeAssistant {
		rows = append(rows, r.status[source.ID])
	}
	for _, source := range r.Config.MQTT {
		rows = append(rows, r.status[source.ID])
	}
	return rows
}

func (r *Runner) update(id string, fn func(*Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == nil {
		r.status = map[string]Status{}
	}
	s := r.status[id]
	s.ID = id
	fn(&s)
	r.status[id] = s
}

func (r *Runner) failure(id, message string) {
	r.update(id, func(s *Status) { s.State = "error"; s.Error = message; s.Failures++ })
}
func (r *Runner) accepted(id string) {
	r.update(id, func(s *Status) { s.State = "running"; s.Error = ""; s.LastSuccess = time.Now().UTC(); s.Samples++ })
}

func (r *Runner) Run(ctx context.Context) error {
	if err := r.Config.Validate(); err != nil {
		return err
	}
	if r.Accept == nil || r.Env == nil {
		return errors.New("source runner requires a recorder and credential lookup")
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(16)
	for _, cfg := range r.Config.HomeAssistant {
		r.update(cfg.ID, func(s *Status) { s.State = "starting" })
		group.Go(func() error { r.runHomeAssistant(ctx, cfg); return nil })
	}
	for _, cfg := range r.Config.MQTT {
		r.update(cfg.ID, func(s *Status) { s.State = "starting" })
		group.Go(func() error { r.runMQTT(ctx, cfg); return nil })
	}
	return group.Wait()
}
