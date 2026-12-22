package simulator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Fields are matched against the desired profile before a response is trusted.
// Readiness is live and is never persisted in robot.json.
type RuntimeStatus struct {
	VMName         string `json:"vm_name"`
	Simulation     bool   `json:"simulation"`
	ProfileVersion int    `json:"profile_version"`
	RobotKind      string `json:"robot_kind"`
	SourceDigest   string `json:"source_digest"`
	PolicyBundle   string `json:"policy_bundle"`
	World          string `json:"world"`
	ClockMode      string `json:"clock_mode"`
	Seed           uint32 `json:"seed"`
	VisualDetail   string `json:"visual_detail"`
	DDSIsolation   string `json:"dds_isolation"`
	Healthy        bool   `json:"healthy"`
	Ready          bool   `json:"ready"`
	Mode           string `json:"mode"`
	Error          string `json:"error"`
	Epoch          uint64 `json:"epoch"`
}

func DDSIsolation(kind string) string {
	if kind == vm.RobotKindSO101 {
		return "disabled"
	}
	return "udp-rtps-loopback"
}

func (s RuntimeStatus) Matches(name string, p RobotProfile) error {
	if s.VMName != name || !s.Simulation || s.ProfileVersion != p.Version || s.RobotKind != p.Kind ||
		s.SourceDigest != p.SourceDigest || s.PolicyBundle != p.PolicyBundle || s.World != p.World ||
		s.ClockMode != p.ClockMode || s.Seed != p.Seed || s.VisualDetail != p.VisualDetail ||
		s.DDSIsolation != DDSIsolation(p.Kind) {
		return fmt.Errorf("sandbox identity does not match this VM's robot profile")
	}
	return nil
}

func NewSandboxClient() *http.Client {
	return &http.Client{
		Timeout: 3 * time.Second,
		// A local sandbox must never redirect a status probe or reset to a different host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{Proxy: nil},
	}

}
func URL(port int) string { return fmt.Sprintf("http://127.0.0.1:%d", port) }

func ReadStatus(ctx context.Context, robotHTTPClient *http.Client, port int) (RuntimeStatus, error) {
	var result RuntimeStatus
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, URL(port)+"/api/status", nil)
	if err != nil {
		return result, err
	}
	resp, err := robotHTTPClient.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("sandbox status returned HTTP %d", resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if err := decoder.Decode(&result); err != nil {
		return result, fmt.Errorf("decoding sandbox status: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return result, fmt.Errorf("sandbox status must be exactly one JSON object")
	}
	return result, nil
}

// Endpoint is read-only: stopped VMs, lost forwards and foreign listeners
// are reported rather than booted, repaired or accepted from robot.json.
func Endpoint(ctx context.Context, robotVMStore func() (*Store, error), name string) (*Store, RobotProfile, int, error) {
	store, err := robotVMStore()
	if err != nil {
		return nil, RobotProfile{}, 0, err
	}
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return store, profile, 0, err
	}
	if !exists {
		return store, profile, 0, robotProfileMissing(store, name)
	}
	port, err := store.TCPPortMapping(ctx, name, vm.RobotSandboxGuestPort)
	if err == nil && port == 0 {
		err = fmt.Errorf("robot sandbox has no live forward; connect to vm:%s to provision it", name)
	}
	return store, profile, port, err
}

// robotProfileMissing explains a VM without a robot profile. A VM that does not
// exist has none either, but "no robot profile" would send the user off to
// configure one on a name that was simply mistyped.
func robotProfileMissing(store *Store, name string) error {
	if st, err := store.Status(name); err == nil && !st.Exists {
		return fmt.Errorf("no VM named %q", name)
	}
	return vm.ErrRobotProfileMissing
}

// Request resolves only an owned local VM's robot endpoint and
// verifies its runtime identity before reading geometry or changing the world.
func Request(ctx context.Context, name, path string) (*http.Response, error) {
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	method := http.MethodGet
	switch path {
	case "/api/scene", "/api/scene/state":
	case "/api/pause", "/api/resume", "/api/reset":
		method = http.MethodPost
	default:
		return nil, fmt.Errorf("unsupported simulator operation")
	}
	_, profile, port, err := Endpoint(ctx, vm.NewStore, name)
	if err != nil {
		return nil, err
	}
	robotHTTPClient := NewSandboxClient()
	defer robotHTTPClient.CloseIdleConnections()
	state, err := ReadStatus(ctx, robotHTTPClient, port)
	if err != nil {
		return nil, err
	}
	if err = state.Matches(name, profile); err != nil {
		return nil, err
	}
	path, body := control(profile.Kind, path)
	req, err := http.NewRequestWithContext(ctx, method, URL(port)+path, body)
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	return robotHTTPClient.Do(req)
}

func control(profile, path string) (string, io.Reader) {
	if (profile == "so101" || profile == "rosmaster-r2") && (path == "/api/pause" || path == "/api/resume") {
		return "/api/pause", strings.NewReader(fmt.Sprintf(`{"paused":%t}`, path == "/api/pause"))
	}
	return path, nil
}
