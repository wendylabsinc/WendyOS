// Package provision writes WendyOS first-boot data to a caller-selected
// config partition. Mounting and releasing media belong to the host.
package provision

import (
	"context"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/wendyconf"
	"os"
	"strings"
	"time"
)

type WiFi = wendyconf.WifiCredential

type Config struct {
	Agent      []byte
	Local      bool
	OwnerKeys  []byte
	WiFi       []WiFi
	Name       string
	Enrollment []byte
}

// Target receives the config-partition files: a mounted directory (disk
// installs) or a FAT32 image (Thor).
type Target interface {
	WriteFile(name string, data []byte, perm os.FileMode) error
}

// Directory writes into a mounted config-partition directory.
type Directory string

// WriteFile syncs each file: on removable media the drive can be pulled the
// moment the install says it is done.
func (d Directory) WriteFile(name string, data []byte, perm os.FileMode) error {
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Write validates input before touching the target. On any error, the caller
// must treat the medium as incomplete. Cancellation is observed between files.
func Write(ctx context.Context, t Target, cfg Config, now time.Time) error {
	creds, deviceName, enrollmentJSON := cfg.WiFi, cfg.Name, cfg.Enrollment
	for _, c := range creds {
		if strings.ContainsAny(c.SSID, "\n\r") || strings.ContainsAny(c.Password, "\n\r") {
			return fmt.Errorf("WiFi SSID and password must not contain newline characters")
		}
	}
	if strings.ContainsAny(deviceName, "\n\r") {
		return fmt.Errorf("device name must not contain newline characters")
	}

	write := func(name string, data []byte, perm os.FileMode) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return t.WriteFile(name, data, perm)
	}

	if len(cfg.Agent) > 0 {
		if err := write("wendy-agent", cfg.Agent, 0o755); err != nil {
			return fmt.Errorf("writing wendy-agent to config partition: %w", err)
		}
		if cfg.Local {
			// Agents without the supervisor ignore it.
			if err := write("wendy-agent.local", nil, 0o644); err != nil {
				return fmt.Errorf("writing wendy-agent.local to config partition: %w", err)
			}
		}
	}

	if len(creds) > 0 || deviceName != "" {
		var conf []byte
		if len(creds) > 0 {
			conf = wendyconf.Marshal(creds)
		}
		if deviceName != "" {
			if len(conf) > 0 {
				conf = append(conf, '\n')
			}
			conf = append(conf, []byte(fmt.Sprintf("[device]\nname = %s\n", deviceName))...)
		}

		if err := write("wendy.conf", conf, 0o644); err != nil {
			return fmt.Errorf("writing wendy.conf to config partition: %w", err)
		}
	}

	// acme-enrollment.json (not provisioning.json): the current agent's
	// applyPreProvisioning treats a cert-less provisioning.json as incomplete
	// and deletes it, so the baked EAB rides a distinct file the agent's
	// first-boot Apply does not yet touch. The device-side reader that runs
	// ACME from it is tracked separately under WDY-3146.
	if len(enrollmentJSON) > 0 {
		if err := write("acme-enrollment.json", enrollmentJSON, 0o600); err != nil {
			return fmt.Errorf("writing acme-enrollment.json to config partition: %w", err)
		}
	}

	if len(cfg.OwnerKeys) > 0 {
		if err := write(wendyconf.OwnerKeysFile, cfg.OwnerKeys, 0o600); err != nil {
			return fmt.Errorf("writing %s to config partition: %w", wendyconf.OwnerKeysFile, err)
		}
	}

	// Clock floor so the device boots with a sane clock even before NTP/Roughtime sync.
	if err := write("clock_floor", wendyconf.FloorBytes(now), 0o644); err != nil {
		return fmt.Errorf("writing clock_floor to config partition: %w", err)
	}

	return nil
}
