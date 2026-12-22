// Package assets bundles offline documentation and skills for chat, MCP and CLI hosts.
package assets

import (
	"cmp"
	"embed"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal"
)

//go:embed skills mcp-skills chatgpt-plugin
var skills embed.FS

// FS preserves the same resource paths in all hosts.
var FS = bundle{docs: internal.OfflineDocs()}

type bundle struct {
	docs fs.FS
}

func (b bundle) Open(name string) (fs.File, error) {
	if name == "docs" || strings.HasPrefix(name, "docs/") {
		return b.docs.Open(name)
	}
	if name != "." {
		return skills.Open(name)
	}
	// Merge only the root directory. All subtrees are disjoint.
	docs, err := fs.ReadDir(b.docs, ".")
	if err != nil {
		return nil, err
	}
	dirs, err := skills.ReadDir(".")
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, docs...)
	slices.SortFunc(dirs, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	root, err := skills.Open(".")
	if err != nil {
		return nil, err
	}
	return &rootDir{File: root, entries: dirs}, nil
}

func (b bundle) ReadFile(name string) ([]byte, error) {
	if name == "docs" || strings.HasPrefix(name, "docs/") {
		return fs.ReadFile(b.docs, name)
	}
	return skills.ReadFile(name)
}

type rootDir struct {
	fs.File
	entries []fs.DirEntry
}

func (d *rootDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n > 0 && len(d.entries) == 0 {
		return nil, io.EOF
	}
	if n <= 0 || n > len(d.entries) {
		n = len(d.entries)
	}
	batch := d.entries[:n]
	d.entries = d.entries[n:]
	return batch, nil
}
