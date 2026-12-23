package main

import (
	"net/http"
	"testing"
)

func TestRobotProxyRejectsCallerEndpointsAndTrailingRequests(t *testing.T) {
	for _, body := range []string{`{"path":"https://example.com"}`, `{"path":"/v1/robot?host=other"}`, `{"path":"/v1/robot","app":"other"}`, `{"path":"/v1/robot"} {"path":"/v1/g1-task"}`, `{"path":"/v1/rooms/../robot"}`} {
		if _, _, err := parseRobotRequest([]byte(body)); err == nil {
			t.Fatal("accepted", body)
		}
	}
	q, method, err := parseRobotRequest([]byte(`{"path":"/v1/rooms"}`))
	if err != nil || method != http.MethodGet || q.Path != "/v1/rooms" {
		t.Fatal(q, method, err)
	}
	_, method, err = parseRobotRequest([]byte(`{"path":"/v1/g1-task","body":{"operation":"stop"}}`))
	if err != nil || method != http.MethodPost {
		t.Fatal(method, err)
	}
}
