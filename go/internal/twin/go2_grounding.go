package twin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const groundingSocket = "/perception/grounding-sam3.sock"
const groundingModel = "grounding-dino-tiny+sam3"

type go2ObjectVision struct {
	activeObjectVision
	source, model  string
	verifierClient *http.Client
}

func selectGo2ObjectVision(ctx context.Context, client *http.Client, preferred, socket string) (go2ObjectVision, error) {
	if preferred == "" || preferred == groundingModel {
		_, err := os.Stat(socket)
		if err == nil {
			return go2ObjectVision{gatewayGrounding{socket, client}, "go2_onboard_camera_dino_sam3", groundingModel, client}, nil
		}
		if preferred == groundingModel || !errors.Is(err, os.ErrNotExist) {
			return go2ObjectVision{}, fmt.Errorf("Go2 object detector unavailable: %w", err)
		}
	}
	model, err := selectVisionModel(ctx, client, 11434, preferred)
	return go2ObjectVision{model, "go2_onboard_camera_local_ollama", model.model, client}, err
}

type gatewayGrounding struct {
	socket string
	ollama *http.Client
}

func (v gatewayGrounding) recognizePlace(ctx context.Context, jpeg []byte) (string, error) {
	model, err := selectVisionModel(ctx, v.ollama, 11434, "")
	if err != nil {
		return "", err
	}
	return model.recognizePlace(ctx, jpeg)
}

func (v gatewayGrounding) locate(ctx context.Context, jpeg []byte, query string) ([4]float64, bool, error) {
	label := normalizeObject(query, 160)
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", v.socket)
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://perception/locate?query="+url.QueryEscape(label), bytes.NewReader(jpeg))
	if err != nil {
		return [4]float64{}, false, err
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return [4]float64{}, false, fmt.Errorf("Go2 object detector unavailable: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return [4]float64{}, false, err
	}
	if response.StatusCode != http.StatusOK {
		return [4]float64{}, false, fmt.Errorf("Go2 object detector returned %s", response.Status)
	}
	return parseGroundingForLabel(strings.TrimSpace(string(body)), label)
}
