package commands

import (
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func (e cloudCertError) CloudCertificateUnauthorized() bool {
	return e.code == cloudpb.CertificateErrorCode_CERTIFICATE_ERROR_UNAUTHORIZED
}
