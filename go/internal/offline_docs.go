// Package internal provides the text-only portion of the documentation site
// to Go hosts. The site stays at its existing location for web publishing.
// Go embed directives can only include files below their package directory.
package internal

import (
	"embed"
	"io/fs"
)

// Exclude site machinery, media and the interactive landing page. Only
// offline-readable reference and guide content belongs in the binary.
//
//go:embed cli/assets/docs/Examples cli/assets/docs/apps cli/assets/docs/architecture cli/assets/docs/clients cli/assets/docs/cloud cli/assets/docs/debugging cli/assets/docs/development/local-mesh-radio.md cli/assets/docs/pki cli/assets/docs/vscode cli/assets/docs/wendy-lite cli/assets/docs/wendy-os-publisher cli/assets/docs/wendyos cli/assets/docs/data.mdx cli/assets/docs/device/entitlements.md cli/assets/docs/getting-started cli/assets/docs/guides cli/assets/docs/hardware cli/assets/docs/installation cli/assets/docs/integrations cli/assets/docs/remote-debugging cli/assets/docs/security
var docs embed.FS

// OfflineDocs retains the docs/ prefix used in Wendy resource paths.
func OfflineDocs() fs.FS {
	root, err := fs.Sub(docs, "cli/assets")
	if err != nil {
		panic(err)
	}
	return root
}
