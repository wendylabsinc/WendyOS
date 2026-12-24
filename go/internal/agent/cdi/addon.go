package cdi

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// AddonSpecDir holds the specs of active driver add-ons, as <vendor>/<class>.json.
var AddonSpecDir = "/usr/lib/wendyos-cdi"

var addonAccessPattern = regexp.MustCompile(`^[rwm]*$`)

// AddonSpecsSupported reports whether this OS image ships the add-on spec directory.
func AddonSpecsSupported() bool {
	info, err := os.Stat(AddonSpecDir)
	return err == nil && info.IsDir()
}

// addonEdits returns the edits a CDI name selects: the spec-level ones, then each
// selected device's. "all" selects the declared devices present on this host.
func addonEdits(name string) (*CDIContainerEdits, error) {
	kind, device, err := appconfig.ParseCDIName(name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(AddonSpecDir, kind+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no active driver add-on provides %s", kind)
	}
	if err != nil {
		return nil, err
	}
	spec, err := parseAddonSpec(data, kind)
	if err != nil {
		return nil, fmt.Errorf("the add-on's CDI spec is invalid: %w", err)
	}

	edits, found := spec.ContainerEdits, false
	for _, d := range spec.Devices {
		if d.Name == device || device == "all" && nodesPresent(d.ContainerEdits.DeviceNodes) {
			edits.DeviceNodes = append(edits.DeviceNodes, d.ContainerEdits.DeviceNodes...)
			edits.Env = append(edits.Env, d.ContainerEdits.Env...)
			found = true
		}
	}
	if !found {
		return nil, errors.New("the add-on declares no such device, or none is present")
	}
	return edits, nil
}

func nodesPresent(nodes []CDIDeviceNode) bool {
	return !slices.ContainsFunc(nodes, func(n CDIDeviceNode) bool {
		_, _, err := oci.ResolveDeviceNode(n.Path, cmp.Or(n.Type, "c"), true)
		return err != nil
	})
}

// parseAddonSpec checks the driver packer's policy again, as an add-on can be
// made without the packer. A field the agent does not know is an error.
func parseAddonSpec(data []byte, kind string) (*CDISpecification, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var spec CDISpecification
	if err := dec.Decode(&spec); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	if spec.Kind != kind {
		return nil, fmt.Errorf("it declares kind %q, not %q", spec.Kind, kind)
	}
	if spec.ContainerEdits == nil {
		spec.ContainerEdits = &CDIContainerEdits{}
	}
	if err := validateAddonEdits(spec.ContainerEdits); err != nil {
		return nil, err
	}
	if len(spec.Devices) == 0 {
		return nil, errors.New("it declares no devices")
	}
	names := make(map[string]bool, len(spec.Devices))
	for _, d := range spec.Devices {
		if _, _, err := appconfig.ParseCDIName(kind + "=" + d.Name); err != nil || d.Name == "all" || names[d.Name] {
			return nil, fmt.Errorf("device name %q is invalid, reserved or used twice", d.Name)
		}
		names[d.Name] = true
		if len(d.ContainerEdits.DeviceNodes) == 0 {
			return nil, fmt.Errorf("device %q has no device nodes", d.Name)
		}
		if err := validateAddonEdits(&d.ContainerEdits); err != nil {
			return nil, fmt.Errorf("device %q: %w", d.Name, err)
		}
	}
	return &spec, nil
}

func validateAddonEdits(edits *CDIContainerEdits) error {
	if len(edits.Hooks) > 0 || len(edits.Mounts) > 0 {
		return errors.New("only deviceNodes and env are allowed")
	}
	for _, n := range edits.DeviceNodes {
		switch {
		case n.HostPath != "" || n.Major != nil || n.Minor != nil || n.FileMode != nil:
			return fmt.Errorf("device node %q: only path, type and permissions are allowed", n.Path)
		case !strings.HasPrefix(n.Path, "/dev/") || strings.Contains(n.Path, ".."):
			return fmt.Errorf("device node %q: path must be under /dev/ without '..'", n.Path)
		case n.Type != "" && n.Type != "c" && n.Type != "b":
			return fmt.Errorf("device node %q: type must be c or b", n.Path)
		case !addonAccessPattern.MatchString(n.Permissions):
			return fmt.Errorf("device node %q: permissions must be made of r, w and m", n.Path)
		}
	}
	return appconfig.ValidateEnvEntries(edits.Env)
}
