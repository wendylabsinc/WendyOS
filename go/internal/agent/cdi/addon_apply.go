package cdi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// AddonEditsAnnotation records what GrantAddonDevices added to a container.
const AddonEditsAnnotation = "sh.wendy/cdi-addon-edits"

type addonRecord struct {
	Nodes []addonNode `json:"nodes"`
	Env   []string    `json:"env,omitempty"`
}

type addonNode struct {
	Path string `json:"path"`
	// Never read back: a renumbered device changes the record, so the start saves it.
	Type   string `json:"type"`
	Major  int64  `json:"major"`
	Minor  int64  `json:"minor"`
	Access string `json:"access"`
	// Shared nodes were already pinned by an earlier grant, which keeps them.
	Shared bool `json:"shared,omitempty"`
}

// GrantAddonDevices adds the devices and variables a driver add-on declares under
// a CDI name. After an error the spec is incomplete and must not be used.
func GrantAddonDevices(spec *oci.Spec, name string) error {
	edits, err := addonEdits(name)
	if err != nil {
		return err
	}
	record, err := decodeAddonRecord(spec)
	if err != nil {
		return err
	}
	for _, n := range edits.DeviceNodes {
		node := addonNode{Path: n.Path, Type: cmp.Or(string(n.Type), "c"), Access: cmp.Or(string(n.Permissions), "rwm")}
		if node.Major, node.Minor, err = oci.ResolveDeviceNode(node.Path, node.Type, true); err != nil {
			return err
		}
		var pin oci.PinnedDevice
		pin, node.Shared = oci.LookupPinnedDevice(spec, node.Path)
		if !node.Shared {
			spec.Linux.Devices = append(spec.Linux.Devices, oci.LinuxDevice{
				Path: node.Path, Type: node.Type, Major: node.Major, Minor: node.Minor,
			})
			oci.RecordPinnedDeviceMapping(spec, oci.PinnedDevice{
				Path: node.Path, Type: node.Type, Major: node.Major, Minor: node.Minor,
			})
		} else if pin.Type != node.Type || pin.Major != node.Major || pin.Minor != node.Minor {
			return fmt.Errorf("%s already names another device in this container", node.Path)
		}
		spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices, oci.LinuxDeviceCgroup{
			Allow: true, Type: node.Type, Major: new(node.Major), Minor: new(node.Minor), Access: node.Access,
		})
		record.Nodes = append(record.Nodes, node)
	}
	// A variable is a default: the image's or the app's own value stays.
	for _, entry := range edits.Env {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(spec.Process.Env, func(e string) bool { return strings.HasPrefix(e, key+"=") }) {
			spec.Process.Env = append(spec.Process.Env, entry)
			record.Env = append(record.Env, entry)
		}
	}

	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if spec.Annotations == nil {
		spec.Annotations = make(map[string]string)
	}
	spec.Annotations[AddonEditsAnnotation] = string(raw)
	return nil
}

// RemoveAddonDevices takes back everything GrantAddonDevices added.
// On error discard the working copy without persisting any changes.
func RemoveAddonDevices(spec *oci.Spec) error {
	record, err := decodeAddonRecord(spec)
	if err != nil {
		return err
	}
	// Newest first: the grant that pinned a path outlives those that share it.
	for _, node := range slices.Backward(record.Nodes) {
		// An older agent repairs the pin but not the record, so match the pin.
		pin, ok := oci.LookupPinnedDevice(spec, node.Path)
		if !ok || pin.Type != node.Type {
			return fmt.Errorf("missing or inconsistent pin for %q", node.Path)
		}
		rules := spec.Linux.Resources.Devices
		for i, r := range slices.Backward(rules) {
			if r.Allow && r.Access == node.Access && r.Type == pin.Type &&
				r.Major != nil && *r.Major == pin.Major && r.Minor != nil && *r.Minor == pin.Minor {
				spec.Linux.Resources.Devices = slices.Delete(rules, i, i+1)
				break
			}
		}
		if len(spec.Linux.Resources.Devices) == len(rules) {
			return fmt.Errorf("missing device rule for %q", node.Path)
		}
		if !node.Shared {
			spec.Linux.Devices = slices.DeleteFunc(spec.Linux.Devices, func(d oci.LinuxDevice) bool { return d.Path == node.Path })
			oci.RemovePinnedDevice(spec, node.Path)
		}
	}
	for _, entry := range record.Env {
		if i := slices.Index(spec.Process.Env, entry); i >= 0 {
			spec.Process.Env = slices.Delete(spec.Process.Env, i, i+1)
		}
	}
	delete(spec.Annotations, AddonEditsAnnotation)
	return nil
}

// An absent annotation is normal before the first grant. A present record
// must identify the nodes to revoke before another grant replaces it.
func decodeAddonRecord(spec *oci.Spec) (addonRecord, error) {
	raw, ok := spec.Annotations[AddonEditsAnnotation]
	if !ok {
		return addonRecord{}, nil
	}
	var record addonRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return addonRecord{}, fmt.Errorf("decoding driver device grant: %w", err)
	}
	if len(record.Nodes) == 0 {
		return addonRecord{}, errors.New("driver device grant has no nodes")
	}
	for _, node := range record.Nodes {
		if !strings.HasPrefix(node.Path, "/dev/") || (node.Type != "c" && node.Type != "b") || !addonAccessPattern.MatchString(node.Access) {
			return addonRecord{}, errors.New("invalid node in driver device grant")
		}
	}
	return record, nil
}
