package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
)

// The MCP adapter executes this fixed reader inside the selected app. Neither
// its JSON arguments nor device observations can select an address or command.
func readQuery(raw, token string, output io.Writer) error {
	if len(raw) > 8192 {
		return errors.New("perception query exceeds 8192 bytes")
	}
	var query perception.ReadQuery
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&query); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected one perception query")
	}
	if err := query.Normalize(time.Now()); err != nil {
		return err
	}
	payload, err := json.Marshal(query)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8098/v1/query", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (512<<10)+1))
	if err != nil {
		return err
	}
	if len(data) > 512<<10 {
		return errors.New("perception response exceeds 512 KiB; narrow the query")
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("perception query failed (%d): %.2048s", response.StatusCode, data)
	}
	if !json.Valid(data) {
		return errors.New("perception returned invalid JSON")
	}
	_, err = output.Write(data)
	return err
}
