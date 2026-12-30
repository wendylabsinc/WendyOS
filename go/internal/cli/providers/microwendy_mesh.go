package providers

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// MeshLiteDevice projects a fresh signed native WendyCom announcement into the
// existing provider model. It carries no live connection or inventory guess.
func MeshLiteDevice(info sessionbroker.OperatorTargetInfo) (models.ExternalDevice, error) {
	return meshstatus.LiteDevice(info)
}
