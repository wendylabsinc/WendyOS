package bridge

/*
#include <stdlib.h>
#include "WendyNative.h"

static inline int store_load(WendyCredentialStore s, void **data, size_t *length) {
	return s.load(s.context, data, length);
}
static inline int store_save(WendyCredentialStore s, void *data, size_t length) {
	return s.save(s.context, data, length);
}
static inline int store_clear(WendyCredentialStore s) {
	return s.clear(s.context);
}
static inline void store_release(WendyCredentialStore s) {
	if (s.release) s.release(s.context);
}
*/
import "C"

import (
	"encoding/json"
	"unsafe"

	"github.com/wendylabsinc/wendy/go/deviceclient"
)

type nativeStore struct{ callbacks C.WendyCredentialStore }

func (s nativeStore) Load() ([]byte, error) {
	var data unsafe.Pointer
	var n C.size_t
	status := C.store_load(s.callbacks, &data, &n)
	defer C.free(data)
	// Match the session loader's limit before converting size_t to C.int.
	if n > 1<<20 || (data == nil && n != 0) {
		return nil, deviceclient.ErrStorage
	}
	defer clear(unsafe.Slice((*byte)(data), int(n)))
	if status != 0 {
		return nil, deviceclient.ErrStorage
	}
	if n == 0 {
		return nil, nil
	}
	return C.GoBytes(data, C.int(n)), nil
}

func (s nativeStore) Save(record []byte) error {
	if len(record) == 0 || len(record) > 1<<20 ||
		C.store_save(s.callbacks, unsafe.Pointer(unsafe.SliceData(record)), C.size_t(len(record))) != 0 {
		return deviceclient.ErrStorage
	}
	return nil
}

func (s nativeStore) Clear() error {
	if C.store_clear(s.callbacks) != 0 {
		return deviceclient.ErrStorage
	}
	return nil
}

//export WendyCameraAccount
func WendyCameraAccount(raw *C.char, callbacks C.WendyCredentialStore) *C.char {
	return takeAccount(raw, callbacks, nil)
}

//export WendyCameraOpaqueAccount
func WendyCameraOpaqueAccount(raw *C.char, callbacks C.WendyCredentialStore, provider C.WendySignerProvider) *C.char {
	return takeAccount(raw, callbacks, &nativeProvider{provider})
}

func takeAccount(raw *C.char, callbacks C.WendyCredentialStore, keys *nativeProvider) *C.char {
	release := func() { C.store_release(callbacks) }
	var r request
	var store deviceclient.CredentialStore
	switch {
	case callbacks.load != nil && callbacks.save != nil && callbacks.clear != nil && callbacks.release != nil:
		store = nativeStore{callbacks}
	case keys != nil && callbacks == (C.WendyCredentialStore{}):
		// An opaque identity can be used for a memory-only account.
	default:
		release()
		return encode(reply{Error: "invalid"})
	}
	if json.Unmarshal([]byte(C.GoString(raw)), &r) != nil || r.Op != "account" {
		release()
		return encode(reply{Error: "invalid"})
	}
	if keys == nil {
		return encode(newAccount(r.Settings, store, release))
	}
	if !keys.valid() {
		release()
		return encode(reply{Error: "invalid"})
	}
	account, err := deviceclient.NewOpaqueAccount(r.Settings, store, keys)
	return encode(registerAccount(account, err, release))
}
