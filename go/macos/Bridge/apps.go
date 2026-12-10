package main

/*
#include "../Sources/Shared/Bridge.h"
*/
import "C"

import (
	"errors"

	"github.com/wendylabsinc/wendy/go/macos/backend"
)

//export WDOpenApp
func WDOpenApp(app *C.char, session C.uint64_t) *C.WDOpenAppResult {
	url, err := desktop.OpenApp(C.GoString(app), uint64(session))
	p := alloc[C.WDOpenAppResult](1)
	p.status = status(err)
	p.url = C.CString(url)
	return p
}

//export WDOpenAppFree
func WDOpenAppFree(p *C.WDOpenAppResult) {
	if p == nil {
		return
	}
	free(p.url)
	free(p.status.message)
	free(p)
}

//export WDOpenTwin
func WDOpenTwin(session C.uint64_t, directory *C.char, policy C.WDTwinUpdatePolicy) *C.WDOpenAppResult {
	update := backend.TwinAskBeforeUpdate
	switch policy {
	case C.WD_TWIN_KEEP:
		update = backend.TwinKeepInstalled
	case C.WD_TWIN_UPDATE:
		update = backend.TwinAllowUpdate
	}
	url, err := desktop.OpenTwin(uint64(session), C.GoString(directory), update)
	p := alloc[C.WDOpenAppResult](1)
	if errors.Is(err, backend.ErrTwinUpdateAvailable) {
		p.twin_update_available = 1
		return p
	}
	p.status = status(err)
	p.url = C.CString(url)
	return p
}
