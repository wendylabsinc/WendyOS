package main

import "testing"

func TestSourceURLsCannotSelectTruthRemoteHostsOrRedirectQueries(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:8925/api/sensors", "http://[::1]:8925/api/sensors"} {
		if endpoint(address, "/api/sensors") != nil {
			t.Fatal(address)
		}
	}
	for _, address := range []string{"http://127.0.0.1:8925/api/state", "http://localhost:8925/api/sensors", "http://example.com:8925/api/sensors", "http://user@127.0.0.1:8925/api/sensors", "http://127.0.0.1:8925/api/sensors?redirect=/api/state", "http://127.0.0.1/api/sensors", "file:///api/sensors", "http://127.0.0.1:8925/api/%73ensors"} {
		if endpoint(address, "/api/sensors") == nil {
			t.Fatal("accepted", address)
		}
	}
}
