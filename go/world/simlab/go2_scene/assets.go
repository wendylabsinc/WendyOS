// Package perceptionassets bundles the RGB models shared by Go2 and camera campaigns.
package perceptionassets

import "embed"

//go:embed perception_models.py sam2-revision.txt sam3-revision.txt
var Files embed.FS
