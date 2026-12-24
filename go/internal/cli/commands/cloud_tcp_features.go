package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
)

type (
	cloudTCPFeatures = cloudrelay.TCPFeatures
	cloudTCPFlow     = cloudrelay.TCPFlow
)

const cloudTCPFeatureTimeout = cloudrelay.TCPFeatureTimeout

// WithCloudTCPFeatureProbe is cloudrelay.WithTCPFeatureProbe.
var WithCloudTCPFeatureProbe = cloudrelay.WithTCPFeatureProbe
