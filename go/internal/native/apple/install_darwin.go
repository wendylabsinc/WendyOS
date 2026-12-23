//go:build darwin && !ios && !wendy_sdk

package main

/*
#include "../../../../sdk/swift/Host/Sources/CWendyHost/include/WendyHost.h"
*/
import "C"

import (
	"context"
	"errors"
	"time"
	"unsafe"

	"github.com/wendylabsinc/wendy/go/internal/native/macinstall"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
)

var installer macinstall.Session

func installStrings(items []string) C.WDInstallStrings {
	v := C.WDInstallStrings{items: alloc[*C.char](len(items)), count: C.size_t(len(items))}
	values := unsafe.Slice(v.items, len(items))
	for i, item := range items {
		values[i] = C.CString(item)
	}
	return v
}

func installResult(v macinstall.View, err error) *C.WDInstallResult {
	p := alloc[C.WDInstallResult](1)
	p.status = status(err)
	p.ticket = C.uint64_t(v.Ticket)
	if v.VerifiesStartup {
		p.verifiesStartup = 1
	}
	if v.Running {
		p.running = 1
	}
	p.title, p.detail, p.version = C.CString(v.Title), C.CString(v.Detail), C.CString(v.Version)
	p.question, p.suggestion = C.CString(v.Question), C.CString(v.Default)
	p.options, p.labels, p.warnings = installStrings(v.Options), installStrings(v.Labels), installStrings(v.Warnings)
	return p
}

//export WDInstallFree
func WDInstallFree(p *C.WDInstallResult) {
	if p == nil {
		return
	}
	for _, v := range []C.WDInstallStrings{p.options, p.labels, p.warnings} {
		for _, s := range unsafe.Slice(v.items, int(v.count)) {
			free(s)
		}
		free(v.items)
	}
	free(p.title)
	free(p.detail)
	free(p.version)
	free(p.question)
	free(p.suggestion)
	free(p.status.message)
	free(p)
}

func installRequest(p *C.WDInstallRequest, fn func(context.Context, macinstall.Request) (macinstall.View, error)) *C.WDInstallResult {
	if p == nil || p.count > 512 || (p.count != 0 && p.answers == nil) {
		return installResult(macinstall.View{}, errors.New("invalid installation request"))
	}
	r := macinstall.Request{
		Board: C.GoString(p.board), Method: C.GoString(p.method), Version: C.GoString(p.version),
		Target: C.GoString(p.target), Name: C.GoString(p.name),
		SSID: C.GoString(p.ssid), Password: C.GoString(p.password), OpenNetwork: p.openNetwork != 0,
		AcceptOpenAccess: p.acceptOpenAccess == 1, Answers: make(map[string]string),
	}
	for _, a := range unsafe.Slice(p.answers, int(p.count)) {
		r.Answers[C.GoString(a.key)] = C.GoString(a.value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return installResult(fn(ctx, r))
}

//export WDInstallTargets
func WDInstallTargets(serial C.int) *C.WDInstallResult {
	return installResult(macinstall.Targets(serial != 0))
}

//export WDInstallQuestion
func WDInstallQuestion(p *C.WDInstallRequest) *C.WDInstallResult {
	return installRequest(p, macinstall.Question)
}

//export WDInstallReview
func WDInstallReview(p *C.WDInstallRequest) *C.WDInstallResult {
	return installRequest(p, installer.Prepare)
}

//export WDInstallStart
func WDInstallStart(ticket C.uint64_t, confirmation *C.char) *C.WDStatus {
	return statusResult(installer.Start(uint64(ticket), C.GoString(confirmation)))
}

//export WDInstallStatus
func WDInstallStatus(ticket C.uint64_t) *C.WDInstallResult {
	return installResult(installer.Status(uint64(ticket)))
}

//export WDInstallCancel
func WDInstallCancel(ticket C.uint64_t) { installer.Cancel(uint64(ticket)) }

//export WDInstallDiscard
func WDInstallDiscard(ticket C.uint64_t) { installer.Discard(uint64(ticket)) }

//export WDInstallAgentCommand
func WDInstallAgentCommand(linux C.int) *C.WDInstallResult {
	label := ""
	if linux != 0 {
		label = installjobs.LinuxDesktopMachineLabel
	}
	return installResult(macinstall.View{Detail: installjobs.DesktopCommand("", "", label)}, nil)
}
