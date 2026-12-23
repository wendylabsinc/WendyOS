//go:build darwin && !ios

package main

/*
#include "../../../../sdk/swift/Host/Sources/CWendyHost/include/WendyHost.h"
*/
import "C"

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/native/host"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

//export WDVerifyFirstBoot
func WDVerifyFirstBoot(address, board, version *C.char, enrollment C.int32_t) *C.WDStatus {
	return statusResult(host.VerifyFirstBoot(context.Background(), onboarding.VerifyOptions{
		Address: C.GoString(address), DeviceType: C.GoString(board), OSVersion: C.GoString(version), RequireEnrollment: enrollment != 0,
	}))
}
