// Package release validates and packages OCI release definitions independently
// of credential selection and registry access.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// Config represents the app configuration embedded in a release.
type Config = appconfig.AppConfig

// AppMismatch reports a requested app that differs from the manifest.
type AppMismatch struct{ Actual string }

func (e *AppMismatch) Error() string {
	return fmt.Sprintf("requested app does not match appId in wendy.json (%s)", e.Actual)
}

// newAppIDPattern is the one app id rule: wendy init writes such ids and
// app create, publish and promote take only these. A device names a release
// image after its app id, and containerd image names are lowercase.
var newAppIDPattern = regexp.MustCompile(`^[a-z0-9.-]+$`)

func CheckAppID(id string) error {
	if !newAppIDPattern.MatchString(id) || appconfig.ValidateAppID(id) != nil {
		return fmt.Errorf("app id %q is not allowed: use lowercase letters, digits, dots and hyphens, for example %q", id, AppIDFromName(id))
	}
	return nil
}

// ValidateNewAppID is CheckAppID with the fix for an id from wendy.json.
func ValidateNewAppID(id string) error {
	if err := CheckAppID(id); err != nil {
		return fmt.Errorf("%w. Rename appId in wendy.json.", err)
	}
	return nil
}

// AppIDFromName turns a directory or project name into an id that follows
// the rule: lowercase, any other character a hyphen.
func AppIDFromName(name string) string {
	id := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(name)))
	if id = strings.Trim(id, ".-"); id == "" {
		return "app"
	}
	return id
}

// AppConfigLabel carries the release's app definition to the device
// (agent services.AppConfigLabel), at most maxAppDefinition bytes.
const (
	AppConfigLabel   = "sh.wendy/app-config"
	maxAppDefinition = 64 << 10
)

// Definition is wendy.json as a release carries it: compact JSON holding
// only the fields AppConfig knows. What the device would refuse is refused
// here, in its words, before anything is built or uploaded.
func Definition(raw []byte, app string) (*Config, []byte, error) {
	cfg, err := appconfig.LoadFromBytes(raw)
	if err != nil {
		return nil, nil, err
	}
	if app != "" && app != cfg.AppID {
		return nil, nil, &AppMismatch{Actual: cfg.AppID}
	}
	if len(cfg.Services) > 0 || cfg.ServiceName != "" {
		return nil, nil, errors.New("apps with several services cannot be deployed yet; deploy each service as its own app")
	}
	if err := ValidateNewAppID(cfg.AppID); err != nil {
		return nil, nil, err
	}
	if err := appconfig.ValidateRequiredEnv(cfg.RequiredEnv, cfg.Env); err != nil {
		return nil, nil, fmt.Errorf("wendy.json: %w", err)
	}
	def, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, err
	}
	if warnings := append(appconfig.ValidateJSON(raw), appconfig.ValidateJSON(def)...); len(warnings) > 0 {
		return nil, nil, fmt.Errorf("%s. A device refuses an app with warnings; fix wendy.json first", strings.Join(warnings, "; "))
	}
	if len(def) > maxAppDefinition {
		return nil, nil, fmt.Errorf("wendy.json is %d bytes as published, over the %d a device accepts", len(def), maxAppDefinition)
	}
	return cfg, def, nil
}

// WithDefinition labels img's config with def; the manifest digest the
// operator signs covers it.
func WithDefinition(img v1.Image, def []byte) (v1.Image, error) {
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cfg := cf.Config
	cfg.Labels = maps.Clone(cfg.Labels)
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	cfg.Labels[AppConfigLabel] = string(def)
	return mutate.Config(img, cfg)
}
