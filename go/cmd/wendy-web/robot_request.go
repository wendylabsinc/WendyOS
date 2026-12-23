package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

type robotProxyRequest struct {
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
}

func parseRobotRequest(data []byte) (robotProxyRequest, string, error) {
	var q robotProxyRequest
	if len(data) > 2<<20 {
		return q, "", errors.New("Robot request is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&q); err != nil {
		return q, "", err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return q, "", errors.New("Robot request must contain one JSON object")
	}
	method := http.MethodPost
	switch q.Path {
	case "/v1/rooms":
		method = http.MethodGet
	case "/v1/robot", "/v1/robot/tasks", "/v1/robot/command", "/v1/robot/camera-target", "/v1/g1-task":
	default:
		return q, "", errors.New("Unsupported robot endpoint")
	}
	return q, method, nil
}
