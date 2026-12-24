// Package assets bundles offline documentation and skills for chat, MCP and CLI hosts.
package assets

import "embed"

// FS includes only the offline-readable portion of the docs site. Keep site
// machinery, media and the interactive landing page out of the binaries.
//
//go:embed skills mcp-skills chatgpt-plugin
//go:embed docs/Examples docs/apps docs/architecture docs/clients
//go:embed docs/cloud docs/debugging docs/development/local-mesh-radio.md docs/pki
//go:embed docs/vscode docs/wendy-lite docs/wendy-os-publisher docs/wendyos
//go:embed docs/data.mdx docs/device/entitlements.md docs/getting-started docs/guides
//go:embed docs/hardware docs/installation docs/integrations docs/remote-debugging
//go:embed docs/security
var FS embed.FS
