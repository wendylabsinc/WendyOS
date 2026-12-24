package bridge

/*
#include <stdlib.h>
#include "WendyNative.h"
*/
import "C"

import (
	"context"
	"sync"
	"sync/atomic"
)

// Native tasks reserve an operation before dispatch so cancellation cannot
// race registration. Only one Run can claim a handle. Reusing a retired handle
// is equivalent to a cancelled call.
type operation struct {
	ctx     context.Context
	cancel  context.CancelFunc
	running atomic.Bool
}

var operations sync.Map

func start() int64 {
	ctx, cancel := context.WithCancel(context.Background())
	id := next.Add(1)
	operations.Store(id, &operation{ctx: ctx, cancel: cancel})
	return id
}

func cancel(id int64) {
	if v, ok := operations.LoadAndDelete(id); ok {
		v.(*operation).cancel()
	}
}

func run(id int64, raw []byte) reply {
	v, ok := operations.Load(id)
	if !ok || !v.(*operation).running.CompareAndSwap(false, true) {
		return reply{Error: "closed"}
	}
	op := v.(*operation)
	defer op.cancel()
	response := dispatch(op.ctx, raw)
	// Cancellation and completion race for the same ID. Only the winner
	// owns the reply, including any pending login or newly opened handle.
	if !operations.CompareAndDelete(id, op) {
		response.discard()
		return reply{Error: "closed"}
	}
	return response
}

//export WendyCameraStart
func WendyCameraStart() C.int64_t { return C.int64_t(start()) }

//export WendyCameraRun
func WendyCameraRun(id C.int64_t, raw *C.char) *C.char {
	return encode(run(int64(id), []byte(C.GoString(raw))))
}

//export WendyCameraCancel
func WendyCameraCancel(id C.int64_t) { cancel(int64(id)) }
