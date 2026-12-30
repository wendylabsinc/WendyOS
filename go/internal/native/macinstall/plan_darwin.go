//go:build darwin && !ios

package macinstall

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/native/macinstall/edl"
	"github.com/wendylabsinc/wendy/go/internal/native/macinstall/jetson"
	"github.com/wendylabsinc/wendy/go/internal/native/macinstall/media"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteinstall"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/provision"
)

// Targets returns identifiers and their labels in matching order. Never
// select a drive or serial port until the user chooses it.
func Targets(serial bool) (View, error) {
	if serial {
		ports, err := liteinstall.Ports()
		var v View
		for _, port := range ports {
			v.Options = append(v.Options, port.ID)
			v.Labels = append(v.Labels, port.Label)
		}
		return v, err
	}
	drives, err := installjobs.Drives()
	if err != nil {
		return View{}, err
	}
	v := View{}
	for _, d := range drives {
		if !d.Removable || d.Capacity <= 0 {
			continue
		}
		v.Options = append(v.Options, d.ID)
		v.Labels = append(v.Labels, fmt.Sprintf("%s · %.1f GB · %s", d.Name, float64(d.Capacity)/1e9, d.ID))
	}
	return v, nil
}

func Question(ctx context.Context, r Request) (View, error) {
	q, err := liteinstall.Next(ctx, r.Version, r.Answers)
	if err != nil {
		return View{}, err
	}
	return View{Title: q.Title, Question: q.Name, Default: q.Default, Version: q.Version, Options: q.Options, Warnings: q.Warnings}, nil
}

func resolve(ctx context.Context, r Request, cfg provision.Config) (View, execute, error) {
	switch r.Method {
	case "serial":
		if r.Board != "esp32" || r.Target == "" {
			return View{}, nil, errors.New("choose a Wendy Lite serial port")
		}
		q, err := Question(ctx, r)
		if err != nil {
			return View{}, nil, err
		}
		if q.Question != "" {
			return View{}, nil, errors.New("finish the board configuration before reviewing")
		}
		var ssid, password string
		if len(cfg.WiFi) > 0 {
			ssid, password = cfg.WiFi[0].SSID, cfg.WiFi[0].Password
		}
		native, err := liteinstall.NativeUSB(r.Target)
		if err != nil {
			return View{}, nil, err
		}
		if !native {
			q.Warnings = append(q.Warnings, "This USB-UART bridge cannot verify the running firmware. Use the board’s native USB port for automatic verification.")
		}
		return View{VerifiesStartup: native, Title: r.Target, Detail: q.Title, Version: q.Version, Warnings: q.Warnings}, func(ctx context.Context, report func(string)) error {
			return liteinstall.Install(ctx, r.Answers, q.Version, r.Target, cfg.Name, ssid, password, report)
		}, nil
	case "edl":
		p, err := edl.Plan(ctx, r.Board, r.Version)
		if err != nil {
			return View{}, nil, err
		}
		return View{Title: p.Target, Detail: p.Identity, Version: p.Version}, func(ctx context.Context, report func(string)) error {
			return p.Install(ctx, cfg, report)
		}, nil
	}
	o, err := options(r)
	if err != nil {
		return View{}, nil, err
	}
	plan, err := installjobs.Plan(ctx, o)
	if err != nil {
		return View{}, nil, err
	}
	if plan.ArtifactURL == "" || plan.ArtifactSHA256 == "" {
		return View{}, nil, errors.New("release has no verifiable image")
	}
	if o.Drive != "" && (plan.Target == nil || !plan.Target.Removable || plan.Target.ID != o.Drive) {
		return View{}, nil, errors.New("choose a removable target")
	}
	j := &onboarding.Job{Plan: plan, Options: o}
	var attachment media.Attachment
	if o.Drive != "" {
		attachment, err = media.Capture(o.Drive)
		if err != nil {
			return View{}, nil, err
		}
	}
	j.Target, err = installjobs.Probe(ctx, j)
	if err != nil {
		return View{}, nil, err
	}
	if o.Drive != "" {
		if err := attachment.Check(j.Target.ID); err != nil {
			return View{}, nil, err
		}
	}
	title := j.Target.Name + " · " + j.Target.ID
	if j.Target.Capacity > 0 {
		title += fmt.Sprintf(" · %.1f GB", float64(j.Target.Capacity)/1e9)
	}
	return View{Title: title, Detail: j.Target.Identity, Version: plan.Version}, func(ctx context.Context, report func(string)) error {
		if err := installjobs.RecheckTarget(ctx, j); err != nil {
			return err
		}
		now := time.Now()
		j.EraseAuthorizedAt = &now
		if plan.Method == "usb-recovery" {
			return jetson.Install(ctx, j, cfg, report)
		}
		return attachment.Install(ctx, j, cfg, report)
	}, nil
}
