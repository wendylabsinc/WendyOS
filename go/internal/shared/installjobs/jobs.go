//go:build darwin || linux || windows

// Package installjobs binds onboarding jobs to host inventory, release catalogs and device connections.
package installjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/analytics"
	"github.com/wendylabsinc/wendy/go/internal/shared/bootcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// Store opens the job store at root, defaulting to the host configuration directory.
func Store(root string) (onboarding.JobStore, error) {
	if root == "" {
		dir, err := config.ConfigDir()
		if err != nil {
			return onboarding.JobStore{}, err
		}
		root = filepath.Join(dir, "install-jobs")
	}
	root, err := filepath.Abs(root)
	return onboarding.JobStore{Root: root, AttemptID: analytics.AttemptID, WithAttemptID: analytics.WithAttemptID}, err
}

// Backend provides install planning, target inspection, durable jobs and boot
// verification to embedded hosts. It cannot launch an installer. The host
// process may be a GUI, so it must never be treated as a CLI worker.
func Backend(connect func(context.Context, string) (*grpcclient.AgentConnection, error)) onboarding.Backend {
	return WithHooks(Hooks(connect))
}

// WithHooks binds a backend to explicit host capabilities. A privileged
// installer requires both a readiness check and a worker launcher.
func WithHooks(hooks onboarding.JobHooks) onboarding.Backend {
	if hooks.Ready == nil {
		hooks.Launch = nil
	}
	return onboarding.Backend{
		Plan:   hooks.Plan,
		Drives: Drives,
		Start: func(ctx context.Context, o onboarding.StartOptions) (*onboarding.Job, error) {
			s, err := Store("")
			if err != nil {
				return nil, err
			}
			return s.Start(ctx, o, hooks)
		},
		Status: func(ctx context.Context, id string) (*onboarding.Job, error) {
			s, err := Store("")
			if err != nil {
				return nil, err
			}
			return s.Status(ctx, id)
		},
		Resume: func(ctx context.Context, o onboarding.ResumeOptions) (*onboarding.Job, error) {
			s, err := Store("")
			if err != nil {
				return nil, err
			}
			return s.Resume(ctx, o, hooks)
		},
	}
}

// Hooks provides the common planning, probing and verification checks. A
// trusted installer executable can add its own Ready and Launch operations.
func Hooks(connect func(context.Context, string) (*grpcclient.AgentConnection, error)) onboarding.JobHooks {
	return onboarding.JobHooks{
		Plan:  Plan,
		Probe: Probe,
		Verify: func(ctx context.Context, j *onboarding.Job, o onboarding.ResumeOptions) (*onboarding.Verification, error) {
			if os.Getenv("WENDY_AGENT_SOCKET") != "" {
				return nil, fmt.Errorf("verify from a host without WENDY_AGENT_SOCKET overriding the explicit target")
			}
			return bootcheck.Verify(ctx, onboarding.VerifyOptions{Address: o.Address, PublicKey: o.PublicKey, DeviceType: j.Plan.DeviceType, OSVersion: j.Plan.Version, Timeout: 15 * time.Second}, connect)
		},
	}
}

func fingerprintInstallTarget(t *onboarding.Target) {
	t.Fingerprint = ""
	b, _ := json.Marshal(t)
	sum := sha256.Sum256(b)
	t.Fingerprint = hex.EncodeToString(sum[:])
}

// Probe re-identifies the current drive or recovery device before a job may write.
func Probe(ctx context.Context, j *onboarding.Job) (*onboarding.Target, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if j.Plan.Method == "usb-recovery" {
		devs, err := listInstallJobRecoveryDevices()
		if err != nil {
			return nil, err
		}
		var match []rcm.RecoveryDevice
		for _, d := range devs {
			if j.Options.DeviceType == ThorDeviceType && d.IsThor() || IsT234RecoveryDevice(j.Options.DeviceType) && OrinRecoveryMatch(j.Options.DeviceType)(d) {
				match = append(match, d)
			}
		}
		if len(match) != 1 {
			return nil, fmt.Errorf("expected exactly one %s in USB recovery; found %d. Check the recovery button sequence and disconnect other matching boards", j.Options.DeviceType, len(match))
		}
		d := match[0]
		if !rcm.ValidChipID(d.ECID) {
			return nil, fmt.Errorf("cannot read the recovery board's chip identity; fix USB permissions or use the interactive installer")
		}
		if d.PathKey == "" {
			return nil, fmt.Errorf("the recovery board has no physical USB path; resumable jobs require a path to correlate the flashing gadget, so use a directly attached USB port or the interactive installer")
		}
		t := &onboarding.Target{ID: d.PathKey, Name: d.Describe(), Identity: "USB chip ID " + d.ECID, USBPath: d.PathKey, USBProduct: d.Product, USBInstance: d.Instance, USBECID: d.ECID}
		if t.ID == "" {
			t.ID = d.Instance
		}
		if t.ID == "" {
			return nil, fmt.Errorf("recovery board has no stable USB location")
		}
		fingerprintInstallTarget(t)
		return t, nil
	}
	if j.Plan.Target == nil {
		return nil, fmt.Errorf("installation plan has no host drive")
	}
	drives, err := inventory(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range drives {
		if d.ID != j.Plan.Target.ID {
			continue
		}
		if d != *j.Plan.Target {
			return nil, fmt.Errorf("drive %s no longer matches the planned model, capacity or removable status; create a new plan", d.ID)
		}
		identity, err := installJobDriveIdentity(ctx, d.ID)
		if err != nil {
			return nil, err
		}
		t := &onboarding.Target{ID: d.ID, Name: d.Name, Capacity: d.Capacity, Removable: d.Removable, Identity: identity}
		fingerprintInstallTarget(t)
		return t, nil
	}
	return nil, fmt.Errorf("planned drive %s is not present in the writable-drive inventory", j.Plan.Target.ID)
}
