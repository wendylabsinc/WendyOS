package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/project"
)

// Keep the original JSON, including fields this CLI version does not understand.
// UseNumber also avoids rounding large integers in those fields during an edit.
type projectObject = project.Object

type projectManifest struct {
	path     string
	original []byte
	mode     os.FileMode
	root     projectObject
	compose  *composeConfig
}

func parseProjectObject(data []byte) (projectObject, error) { return project.Parse(data) }

func loadProjectManifest(path string) (*projectManifest, error) {
	if path == "" {
		path = "wendy.json"
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, "wendy.json")
	}
	// Editing a symlink should update its target, not replace the link itself.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	doc := &projectManifest{path: path, mode: 0o644, root: projectObject{}}
	for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), name)); err == nil {
			doc.compose, _, err = projectinput.ParseComposeFile(filepath.Dir(path))
			if err != nil {
				return nil, err
			}
			break
		}
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return doc, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	doc.mode, doc.original = info.Mode().Perm(), data
	doc.root, err = parseProjectObject(data)
	if err != nil {
		return doc, fmt.Errorf("%s: %w; use `wendy project edit --raw` to repair the JSON", path, err)
	}
	return doc, nil
}

func (d *projectManifest) requireExisting() error {
	if d.original == nil {
		return fmt.Errorf("no manifest at %s; run `wendy project` to create one for this project, or `wendy init` to scaffold a new app", d.path)
	}
	return nil
}

func (d *projectManifest) scope(service string) (projectObject, error) {
	if service == "" {
		return d.root, nil
	}
	services, ok := d.root["services"].(map[string]any)
	if !ok && d.root["services"] != nil {
		return nil, fmt.Errorf("services must be an object; use `wendy project edit --raw` to repair it")
	}
	if raw, exists := services[service]; exists {
		obj, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("services.%s must be an object", service)
		}
		return obj, nil
	}
	if d.compose != nil {
		if _, exists := d.compose.Services[service]; exists {
			if services == nil {
				services = projectObject{}
				d.root["services"] = services
			}
			obj := projectObject{}
			services[service] = obj
			return obj, nil
		}
	}
	return nil, fmt.Errorf("unknown service %q; use `wendy project show` to see the services", service)
}

func (d *projectManifest) data() ([]byte, error) {
	data, err := json.MarshalIndent(d.root, "", "  ")
	return append(data, '\n'), err
}

func (d *projectManifest) validate() ([]string, error) {
	data, err := d.data()
	if err != nil {
		return nil, err
	}
	warnings, err := project.Validate(data, d.compose != nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d.path, err)
	}
	return warnings, nil
}

func (d *projectManifest) save() error {
	_, err := project.Save(d.path, d.root, d.original, d.mode, d.compose != nil)
	return err
}

type projectChange = project.Change

func projectChanges(before, after any, path string) []projectChange {
	return project.Changes(before, after, path)
}
