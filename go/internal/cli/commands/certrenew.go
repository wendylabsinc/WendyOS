package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"

// ensureFreshCertificateFn is the pre-flight entry point, indirected so tests
// of the callers do not perform network I/O.
var ensureFreshCertificateFn = cloudaccess.EnsureFreshCertificate
