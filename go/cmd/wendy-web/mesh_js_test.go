//go:build js && wasm

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/browserauth"
)

func TestFleetMeshRequiresMatchingCloudSession(t *testing.T) {
	b := bridge{bridgeWorker: true, auth: &browserauth.Session{}}
	_, err := b.handle(request{Method: "mesh-topology", Params: json.RawMessage(`{"id":"device","tenant":"other"}`)})
	if err == nil || !strings.Contains(err.Error(), "organization changed") {
		t.Fatalf("expected tenant check before opening a topology tunnel, got %v", err)
	}
}
