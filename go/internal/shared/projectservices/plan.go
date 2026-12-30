package projectservices

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Plan is a snapshot of a selected service group. Configs contains the
// deployment payloads, Lifecycle only the host metadata scoped to each service.
// Compose projects can have a companion wendy.json in App.
type Plan struct {
	AppID, ProjectName string
	App                *appconfig.AppConfig
	Compose            *projectinput.ComposeConfig
	Services           map[string]*appconfig.ServiceConfig
	Ordered            []string
	Configs, Lifecycle map[string]*appconfig.AppConfig
	AppLifecycle       *appconfig.AppConfig
	Environment        map[string][]string
	Warnings           []string
}

// PlanCompose resolves Compose dependencies and merges the optional companion
// before any build starts. Explicit environment overrides have highest priority.
func PlanCompose(dir string, overrides []string) (*Plan, error) {
	cfg, file, err := projectinput.ParseComposeFile(dir)
	if err != nil {
		return nil, err
	}
	if len(cfg.Services) == 0 {
		return nil, fmt.Errorf("%s defines no services", file)
	}
	companion, warnings, err := appconfig.LoadComposeCompanion(dir)
	if err != nil {
		return nil, fmt.Errorf("companion wendy.json: %w", err)
	}
	warnings = append(warnings, projectinput.ComposeCompanionWarnings(companion, cfg)...)
	projectName := strings.ToLower(filepath.Base(dir))
	configs, extra, err := projectinput.BuildComposeServiceConfigs(projectName, cfg, companion)
	if err != nil {
		return nil, err
	}
	ordered, err := projectinput.ServiceOrder(cfg)
	if err != nil {
		return nil, err
	}
	p := &Plan{
		AppID: ComposeAppID(projectName, companion, configs), ProjectName: projectName, App: companion, Compose: cfg,
		Ordered: ordered, Configs: configs, Lifecycle: ComposeServiceLifecycleConfigs(configs, companion),
		Environment: make(map[string][]string, len(cfg.Services)), Warnings: append(warnings, extra...),
	}
	if companion != nil {
		p.AppLifecycle = AppLifecycleConfig(p.AppID, companion)
	}
	global := projectenv.Service(companion, nil)
	for _, name := range ordered {
		var service *appconfig.ServiceConfig
		if companion != nil {
			service = companion.Services[name]
		}
		p.Environment[name] = projectenv.Merge(global, ComposeEnv(cfg.Services[name]), projectenv.Service(nil, service), overrides)
	}
	return p, nil
}

// PlanServices expands a Wendy services-map selection to include transitive
// dependencies. A subset cannot satisfy app-wide lifecycle guarantees.
func PlanServices(app *appconfig.AppConfig, only string, overrides []string) (*Plan, error) {
	if app == nil || len(app.Services) == 0 {
		return nil, fmt.Errorf("project defines no services")
	}
	services, err := projectcheck.ServiceSubset(app.Services, only)
	if err != nil {
		return nil, err
	}
	for name, svc := range services {
		if svc == nil {
			return nil, fmt.Errorf("service %q has no configuration", name)
		}
	}
	ordered, err := appconfig.ServiceTopoOrder(services)
	if err != nil {
		return nil, err
	}
	p := &Plan{
		AppID: app.AppID, ProjectName: app.AppID, App: app, Services: services, Ordered: ordered,
		Configs:     make(map[string]*appconfig.AppConfig, len(services)),
		Lifecycle:   make(map[string]*appconfig.AppConfig, len(services)),
		Environment: projectenv.Effective(app, services, overrides),
	}
	if only == "" {
		p.AppLifecycle = AppLifecycleConfig(app.AppID, app)
	}
	for _, name := range ordered {
		p.Configs[name] = ServiceCreateConfig(app, name, services[name])
		p.Lifecycle[name] = ServiceLifecycleConfig(app.AppID, name, services[name])
	}
	return p, nil
}

// OrderedConfigs returns the per-service payloads in dependency order.
func (p *Plan) OrderedConfigs() []*appconfig.AppConfig {
	configs := make([]*appconfig.AppConfig, 0, len(p.Ordered))
	for _, name := range p.Ordered {
		configs = append(configs, p.Configs[name])
	}
	return configs
}

// LifecycleConfigs puts group endpoints first and never repeats inherited
// entitlements as service endpoints.
func (p *Plan) LifecycleConfigs(names []string) []*appconfig.AppConfig {
	configs := []*appconfig.AppConfig{p.AppLifecycle}
	for _, name := range names {
		configs = append(configs, p.Lifecycle[name])
	}
	return configs
}

// Input describes a service image source. A blank context means the Compose
// service uses an existing image and needs no builder.
type Input struct {
	Context, Dockerfile, Repository string
	Arguments                       map[string]string
}

// BuildInput chooses the same image repository for local and remote builds.
func (p *Plan) BuildInput(dir, name string) (Input, error) {
	if p.Compose != nil {
		svc := p.Compose.Services[name]
		context, file, args, err := projectinput.ComposeBuildContext(svc, dir)
		if err != nil {
			return Input{}, fmt.Errorf("service %s: %w", name, err)
		}
		if context == "" && svc.Image == "" {
			return Input{}, fmt.Errorf("service %s: no image or build directive", name)
		}
		return Input{Context: context, Dockerfile: file, Repository: p.ProjectName + "-" + name, Arguments: args}, nil
	}
	svc := p.Services[name]
	if svc == nil {
		return Input{}, fmt.Errorf("unknown service %q", name)
	}
	return Input{Context: filepath.Join(dir, svc.Context), Repository: ServiceImageRepo(p.AppID, name)}, nil
}

// BuildArgs applies target hints before user-declared Compose build arguments.
// The services-map path omits WENDY_DEBUG for release builds.
func (p *Plan) BuildArgs(version *agentpb.GetAgentVersionResponse, debug bool, arguments map[string]string, hints func(map[string]string, *agentpb.GetAgentVersionResponse)) map[string]string {
	result := map[string]string{"WENDY_PLATFORM": WendyPlatform(version.GetDeviceType())}
	if p.Compose != nil || debug {
		result["WENDY_DEBUG"] = strconv.FormatBool(debug)
	}
	if hints != nil {
		hints(result, version)
	}
	maps.Copy(result, arguments)
	return result
}

// CreateRequest builds the exact request used for validation and replacement.
// Command arguments are kept separate to preserve embedded spaces and newlines.
func (p *Plan) CreateRequest(name string, port int, policy *agentpb.RestartPolicy) (*agentpb.CreateContainerRequest, error) {
	cfg := p.Configs[name]
	if cfg == nil {
		return nil, fmt.Errorf("unknown service %q", name)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshaling config for service %s: %w", name, err)
	}
	req := &agentpb.CreateContainerRequest{
		AppName: cfg.ContainerName(), AppConfig: data, RestartPolicy: policy, Env: p.Environment[name],
	}
	repo := ServiceImageRepo(p.AppID, name)
	if p.Compose != nil {
		svc := p.Compose.Services[name]
		repo = p.ProjectName + "-" + name
		if svc.Build.IsZero() {
			if svc.Image == "" {
				return nil, fmt.Errorf("service %s: no image or build directive", name)
			}
			req.ImageName = NormalizeImageRef(svc.Image)
		}
		req.Cmd, req.UserArgs = ComposeArgv(svc)
		if policy.GetMode() == agentpb.RestartPolicyMode_DEFAULT && svc.Restart != "" {
			req.RestartPolicy = ComposeRestartPolicy(svc.Restart)
		}
	}
	if req.ImageName == "" {
		req.ImageName = fmt.Sprintf("localhost:%d/%s:latest", port, repo)
	}
	return req, nil
}

// WendyPlatform maps the target family to its Docker build argument.
func WendyPlatform(deviceType string) string {
	switch deviceType {
	case "jetson-agx-orin", "jetson-orin-nano", "jetson-agx-thor":
		return "nvidia-jetson"
	default:
		return "generic"
	}
}
