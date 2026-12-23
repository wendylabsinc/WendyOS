// The bridge uses opaque handles and copies each response to caller-owned
// memory. Never retain Go pointers across the language boundary.
package bridge

/*
#include <stdlib.h>
#include "WendyNative.h"
*/
import "C"
import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/viewer"
)

type request struct {
	Attempt             string                `json:"attempt"`
	Settings            deviceclient.Settings `json:"settings"`
	Email               string                `json:"email"`
	UnlockAfterRedirect bool                  `json:"unlockAfterRedirect,omitempty"`
	Redirect            string                `json:"redirect"`
	Callback            string                `json:"callback"`

	OnlineOnly bool   `json:"onlineOnly"`
	Op         string `json:"op"`
	Handle     int64  `json:"handle"`
	Tenant     string `json:"tenant"`
	Asset      string `json:"asset"`
	ID         string `json:"id"`
	Login      []byte `json:"login"`
}
type reply struct {
	Attempt     string                `json:"attempt,omitempty"`
	cancelLogin func()                // Private cleanup if the caller never receives the sign-in URL.
	URL         string                `json:"url,omitempty"`
	Profile     *deviceclient.Profile `json:"profile,omitempty"`

	Handle  int64                `json:"handle,omitempty"`
	Assets  []deviceclient.Asset `json:"assets,omitempty"`
	Apps    []viewer.Application `json:"apps,omitempty"`
	Cameras []viewer.Camera      `json:"cameras,omitempty"`
	Error   string               `json:"error,omitempty"`
}

var next atomic.Int64
var objects sync.Map
var connect = viewer.Connect

func save(v interface{ Close() }) reply {
	h := next.Add(1)
	objects.Store(h, v)
	return reply{Handle: h}
}
func call(ctx context.Context, r request) reply {
	if r.Op == "close" {
		closeHandle(r.Handle)
		return reply{}
	}
	if ctx.Err() != nil {
		return reply{Error: bridgeFailure(ctx.Err())}
	}
	if r.Op == "account" {
		return newAccount(r.Settings, nil, func() {})
	}
	if r.Op == "connect" {
		d, e := connect(ctx, r.Login, r.Tenant, r.Asset)
		if e != nil {
			return reply{Error: bridgeFailure(e)}
		}
		return save(d)
	}
	v, ok := objects.Load(r.Handle)
	if !ok {
		return reply{Error: "closed"}
	}
	switch x := v.(type) {
	case *accountHandle:
		return x.call(ctx, r)
	case *viewer.Device:
		switch r.Op {
		case "apps":
			apps, e := x.Apps(ctx)
			return reply{Apps: apps, Error: bridgeFailure(e)}
		case "startApp":
			return reply{Error: bridgeFailure(x.StartApp(ctx, r.ID))}
		case "stopApp":
			return reply{Error: bridgeFailure(x.StopApp(ctx, r.ID))}
		case "list":
			cams, e := x.Cameras(ctx)
			return reply{Cameras: cams, Error: bridgeFailure(e)}
		case "open":
			s, e := x.OpenContext(ctx, context.Background(), r.ID)
			if e != nil {
				return reply{Error: bridgeFailure(e)}
			}
			return save(s)
		}
	}
	return reply{Error: "invalid"}
}
func (r reply) discard() {
	if r.cancelLogin != nil {
		r.cancelLogin()
	}
	if r.Handle != 0 {
		closeHandle(r.Handle)
	}
}

func closeHandle(id int64) {
	if v, ok := objects.LoadAndDelete(id); ok {
		v.(interface{ Close() }).Close()
	}
}

func dispatch(parent context.Context, raw []byte) reply {
	var r request
	if json.Unmarshal(raw, &r) != nil {
		return reply{Error: "invalid"}
	}
	ctx, done := context.WithTimeout(parent, 30*time.Second)
	defer done()
	response := call(ctx, r)
	if ctx.Err() != nil {
		response.discard()
		return reply{Error: bridgeFailure(ctx.Err())}
	}
	return response
}

func encode(response reply) *C.char {
	out, _ := json.Marshal(response)
	return C.CString(string(out))
}

//export WendyCameraCall
func WendyCameraCall(raw *C.char) *C.char {
	return encode(dispatch(context.Background(), []byte(C.GoString(raw))))
}

func readChunk(handle int64) ([]byte, string) {
	value, ok := objects.Load(handle)
	if !ok {
		return nil, "closed"
	}
	stream, ok := value.(*viewer.Stream)
	if !ok {
		return nil, "invalid"
	}
	data, err := stream.Next()
	return data, bridgeFailure(err)
}

//export WendyCameraNext
func WendyCameraNext(handle C.int64_t) C.WendyCameraChunk {
	data, failure := readChunk(int64(handle))
	if failure != "" {
		return C.WendyCameraChunk{failure: C.CString(failure)}
	}
	if len(data) == 0 {
		return C.WendyCameraChunk{}
	}
	return C.WendyCameraChunk{data: C.CBytes(data), length: C.size_t(len(data))}
}
