//go:build darwin && !ios

// Package macinstall owns a single interactive installation. The GUI reviews
// an immutable plan and must explicitly authorize that exact plan to run.
package macinstall

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/provision"
)

// Request contains the choices displayed before the final erase confirmation.
type Request struct {
	Board, Method, Version, Target, Name, SSID, Password string
	OpenNetwork, AcceptOpenAccess                        bool
	Answers                                              map[string]string
}

// View contains no provisioning secrets. A nonzero ticket identifies the
// exact target, release and settings that the operator has just reviewed.
type View struct {
	Ticket                                    uint64
	Title, Detail, Version, Question, Default string
	Options, Labels, Warnings                 []string
	Running, VerifiesStartup                  bool
}
type execute func(context.Context, func(string)) error

type Session struct {
	mu      sync.Mutex
	counter uint64
	view    View
	pending execute
	expires time.Time
	cancel  context.CancelFunc
	failure error
}

func (s *Session) Prepare(ctx context.Context, r Request) (View, error) {
	r.Answers = maps.Clone(r.Answers)
	return s.prepare(ctx, r, func(ctx context.Context, r Request, cfg provision.Config) (View, execute, error) {
		v, run, err := resolve(ctx, r, cfg)
		if err != nil {
			return View{}, nil, err
		}
		return v, func(ctx context.Context, report func(string)) error {
			store, err := installjobs.Store("")
			if err != nil {
				return err
			}
			release, err := store.TryAcquireHost()
			if err != nil {
				return err
			}
			if release == nil {
				return errors.New("another installation is running on this Mac")
			}
			defer release()
			clean := func(text string) string {
				if r.Password != "" {
					return strings.ReplaceAll(text, r.Password, "••••")
				}
				return text
			}
			if err := run(ctx, func(detail string) { report(clean(detail)) }); err != nil {
				return errors.New(clean(err.Error()))
			}
			return nil
		}, nil
	})
}

func (s *Session) prepare(ctx context.Context, r Request, plan func(context.Context, Request, provision.Config) (View, execute, error)) (View, error) {
	s.mu.Lock()
	if s.view.Running {
		s.mu.Unlock()
		return View{}, errors.New("an installation is running")
	}
	s.counter++
	ticket := s.counter
	s.view = View{}
	s.pending = nil
	s.failure = nil
	s.mu.Unlock()
	cfg, err := configuration(r)
	if err != nil {
		return View{}, err
	}
	if r.Method != "serial" && !r.AcceptOpenAccess {
		return View{}, errors.New("confirm Unsecured / Open device access or use wendy os install for restricted access")
	}
	view, run, err := plan(ctx, r, cfg)
	if err != nil {
		return View{}, err
	}
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	if run == nil || view.Title == "" || view.Version == "" {
		return View{}, errors.New("the target or release could not be identified")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counter != ticket {
		return View{}, errors.New("installation choices changed")
	}
	view.Ticket = ticket
	s.view = view
	s.expires = time.Now().Add(10 * time.Minute)
	s.pending = run
	// A dismissed sheet or an abandoned review cannot retain credentials indefinitely.
	time.AfterFunc(10*time.Minute, func() { s.Discard(ticket) })
	return view, nil
}

func configuration(r Request) (provision.Config, error) {
	var cfg provision.Config
	p := &onboarding.Provisioning{DeviceName: r.Name}
	switch {
	case r.OpenNetwork && (r.SSID == "" || r.Password != ""):
		return cfg, errors.New("an open network requires a Wi-Fi name and no password")
	case r.SSID != "" && r.Password == "" && !r.OpenNetwork:
		return cfg, errors.New("enter the Wi-Fi password or select Open network")
	}
	if r.SSID != "" || r.Password != "" {
		p.WiFi = []onboarding.WiFiNetwork{{SSID: r.SSID, Password: r.Password}}
	}
	n, err := onboarding.NormalizeProvisioning(p)
	if err != nil {
		return cfg, err
	}
	cfg.Name = n.DeviceName
	for _, w := range n.WiFi {
		cfg.WiFi = append(cfg.WiFi, provision.WiFi{SSID: w.SSID, Password: w.Password})
	}
	return cfg, nil
}

// Start consumes the ticket once. Credentials and device options cannot be
// changed between the review and execution calls.
func (s *Session) Start(ticket uint64, confirmation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if confirmation != "ERASE" {
		return errors.New("type ERASE to confirm the selected target")
	}
	if ticket == 0 || ticket != s.view.Ticket || s.pending == nil || time.Now().After(s.expires) {
		return errors.New("review the target again before starting")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	run := s.pending
	s.pending = nil
	s.view.Running = true
	s.view.Detail = "Checking the selected device…"
	go func() {
		defer cancel()
		err := run(ctx, func(detail string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.view.Ticket == ticket && s.view.Running && ctx.Err() == nil {
				s.view.Detail = strings.TrimSpace(detail)
			}
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		s.view.Running = false
		s.cancel = nil
		s.failure = err
		if err != nil {
			s.view.Detail = "Installation did not complete."
		} else {
			s.view.Detail = "Installation complete."
		}
	}()
	return nil
}

func (s *Session) Status(ticket uint64) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ticket == 0 || s.view.Ticket != ticket {
		return View{}, errors.New("the installation has expired")
	}
	return s.view, s.failure
}

func (s *Session) Cancel(ticket uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view.Ticket == ticket && s.cancel != nil {
		s.cancel()
		s.view.Detail = "Waiting for the installer to stop safely…"
	}
}

func (s *Session) Discard(ticket uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view.Ticket == ticket && !s.view.Running {
		s.pending = nil
		s.failure = nil
		s.view = View{}
	}
}

func options(r Request) (onboarding.Options, error) {
	o := onboarding.Options{DeviceType: r.Board, Version: r.Version, Drive: r.Target}
	switch r.Method {
	case "sd", "nvme":
		o.Storage = r.Method
	case "rootfsNVMe", "rootfsSD", "recoveryNVMe", "recoveryEMMC", "thorRecovery":
		o.Carrier = "developer-kit"
		switch r.Method {
		case "rootfsNVMe":
			o.RootfsOnly = true
			o.Storage = "nvme"
		case "rootfsSD":
			o.RootfsOnly = true
			o.Storage = "sd"
		case "recoveryNVMe":
			o.Storage = "nvme"
		case "recoveryEMMC":
			o.Storage = "emmc"
		}
	default:
		return o, fmt.Errorf("unknown installation method %q", r.Method)
	}
	media := o.RootfsOnly || o.Carrier == ""
	if media != (o.Drive != "") {
		return o, errors.New("choose one external drive for a media installation only")
	}
	return o, nil
}
