// The bridge uses opaque handles and copies each response to caller-owned
// memory. Never retain Go pointers across the language boundary.
package main

/*
#include <stdlib.h>
#include "WendyNative.h"
*/
import "C"
import (
	"context"
	"encoding/json"
	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/viewer"
	"sync"
	"sync/atomic"
	"time"
)

type request struct {
	Settings deviceclient.Settings `json:"settings"`
	Email    string                `json:"email"`
	Redirect string                `json:"redirect"`
	Callback string                `json:"callback"`

	Op     string `json:"op"`
	Handle int64  `json:"handle"`
	Tenant string `json:"tenant"`
	Asset  string `json:"asset"`
	ID     string `json:"id"`
	Login  []byte `json:"login"`
}
type reply struct {
	URL     string                `json:"url,omitempty"`
	Profile *deviceclient.Profile `json:"profile,omitempty"`

	Handle  int64           `json:"handle,omitempty"`
	Cameras []viewer.Camera `json:"cameras,omitempty"`
	Error   string          `json:"error,omitempty"`
}

var next atomic.Int64
var objects sync.Map
var connect = viewer.Connect

func save(v any) reply { h := next.Add(1); objects.Store(h, v); return reply{Handle: h} }
func call(r request) reply {
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if r.Op == "account" {
		a, e := deviceclient.NewAccount(r.Settings, nil)
		if e != nil {
			return reply{Error: viewer.Failure(e)}
		}
		return save(a)
	}
	if r.Op == "connect" {
		d, e := connect(ctx, r.Login, r.Tenant, r.Asset)
		if e != nil {
			return reply{Error: viewer.Failure(e)}
		}
		return save(d)
	}
	if r.Op == "close" {
		if v, ok := objects.LoadAndDelete(r.Handle); ok {
			switch x := v.(type) {
			case interface{ Close() }:
				x.Close()
			case *deviceclient.Account:
				x.Cancel()
			}
		}
		return reply{}
	}
	v, ok := objects.Load(r.Handle)
	if !ok {
		return reply{Error: "closed"}
	}
	switch x := v.(type) {
	case *deviceclient.Account:
		switch r.Op {
		case "begin":
			u, e := x.Begin(ctx, r.Email, r.Redirect)
			return reply{URL: u, Error: viewer.Failure(e)}
		case "complete":
			profile, e := x.Complete(ctx, r.Callback)
			if e != nil {
				return reply{Error: viewer.Failure(e)}
			}
			return reply{Profile: &profile}
		case "cancelLogin":
			x.Cancel()
			return reply{}
		case "signOut":
			return reply{Error: viewer.Failure(x.SignOut(ctx))}
		case "connectAccount":
			device, e := viewer.ConnectAccount(ctx, x, r.Asset)
			if e != nil {
				return reply{Error: viewer.Failure(e)}
			}
			return save(device)
		}
	case *viewer.Device:
		switch r.Op {
		case "list":
			cams, e := x.Cameras(ctx)
			return reply{Cameras: cams, Error: viewer.Failure(e)}
		case "open":
			s, e := x.Open(context.Background(), r.ID)
			if e != nil {
				return reply{Error: viewer.Failure(e)}
			}
			return save(s)
		}
	}
	return reply{Error: "invalid"}
}
func dispatch(raw []byte) []byte {
	var r request
	if json.Unmarshal(raw, &r) != nil {
		return []byte(`{"error":"invalid"}`)
	}
	out, _ := json.Marshal(call(r))
	return out
}

//export WendyCameraCall
func WendyCameraCall(raw *C.char) *C.char {
	return C.CString(string(dispatch([]byte(C.GoString(raw)))))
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
	return data, viewer.Failure(err)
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

func main() {}
