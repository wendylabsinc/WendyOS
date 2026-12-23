// Package project edits Wendy manifests without discarding unknown fields.
package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
)

// Object keeps unknown keys and uses json.Number for lossless editing.
type Object = map[string]any

// Parse reads a single JSON object without applying deployment policy.
func Parse(data []byte) (Object, error) {
	if !json.Valid(data) {
		return nil, fmt.Errorf("manifest must contain valid JSON")
	}
	var obj Object
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&obj); err != nil || obj == nil {
		return nil, fmt.Errorf("manifest must be a JSON object")
	}
	return obj, nil
}

// Validate applies either standalone or Compose companion validation.
func Validate(data []byte, companion bool) ([]string, error) {
	cfg, err := appconfig.LoadFromBytes(data)
	if err != nil {
		return nil, err
	}
	if companion {
		err = cfg.ValidateComposeCompanion()
	} else {
		err = cfg.Validate()
	}
	if err != nil {
		return nil, err
	}
	return appconfig.ValidateJSON(data), nil
}

// Edit loads a manifest, applies a change, validates it and writes it atomically.
// Missing files start with an empty object. An edit error leaves the file untouched.
// The caller chooses whether this is a Compose companion.
func Edit(path string, companion bool, change func(Object) error) ([]string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	original, err := os.ReadFile(path)
	doc := Object{}
	mode := os.FileMode(0644)
	if err == nil {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		mode = info.Mode().Perm()
		doc, err = Parse(original)
		if err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := change(doc); err != nil {
		return nil, err
	}
	return Save(path, doc, original, mode, companion)
}

// Save validates and replaces a previously read manifest. A nil original
// means the file must be absent. Use Edit for the common load-and-save case.
func Save(path string, doc Object, original []byte, mode os.FileMode, companion bool) ([]string, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	warnings, err := Validate(data, companion)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if original == nil {
		err := atomicfile.Create(path, data, mode.Perm())
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s changed while you were editing; reopen the project and try again: %w", path, os.ErrExist)
		}
		return warnings, err
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(current, original) {
		return nil, fmt.Errorf("%s changed while you were editing; reopen the project and try again", path)
	}
	return warnings, atomicfile.Write(path, data, mode.Perm())
}

type Change struct {
	Path   string `json:"path"`
	Before any    `json:"before"`
	After  any    `json:"after"`
}

// Use JSON Pointer paths so service names and environment keys are unambiguous.
func Changes(before, after any, path string) []Change {
	if reflect.DeepEqual(before, after) {
		return nil
	}
	if a, ok := before.([]any); ok {
		if b, ok := after.([]any); ok {
			var changes []Change
			for i := 0; i < max(len(a), len(b)); i++ {
				var av, bv any
				if i < len(a) {
					av = a[i]
				}
				if i < len(b) {
					bv = b[i]
				}
				if av == nil && bv == nil && (i >= len(a) || i >= len(b)) {
					changes = append(changes, Change{Path: fmt.Sprintf("%s/%d", path, i)})
				} else {
					changes = append(changes, Changes(av, bv, fmt.Sprintf("%s/%d", path, i))...)
				}
			}
			return changes
		}
	}
	if a, ok := before.(map[string]any); ok || before == nil {
		if b, ok := after.(map[string]any); ok || after == nil {
			keys := map[string]bool{}
			for k := range a {
				keys[k] = true
			}
			for k := range b {
				keys[k] = true
			}
			names := make([]string, 0, len(keys))
			for k := range keys {
				names = append(names, k)
			}
			slices.Sort(names)
			var changes []Change
			for _, k := range names {
				child := strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
				av, aExists := a[k]
				bv, bExists := b[k]
				if aExists != bExists && av == nil && bv == nil {
					changes = append(changes, Change{Path: path + "/" + child})
				} else {
					changes = append(changes, Changes(av, bv, path+"/"+child)...)
				}
			}
			if len(names) > 0 {
				return changes
			}
		}
	}
	return []Change{{Path: path, Before: redactProjectValue(before, path), After: redactProjectValue(after, path)}}
}

func redactProjectValue(value any, path string) any {
	lower := strings.ToLower(path)
	if value != nil && (strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.HasSuffix(lower, "/env") || strings.Contains(lower, "/env/")) {
		return "<redacted>"
	}
	switch v := value.(type) {
	case map[string]any:
		out := Object{}
		for k, item := range v {
			out[k] = redactProjectValue(item, path+"/"+k)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactProjectValue(item, path)
		}
		return out
	}
	return value
}
