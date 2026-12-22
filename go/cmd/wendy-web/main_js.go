//go:build js && wasm

// wendy-web exposes the existing Wendy gRPC client to a browser Web Worker.
// Credentials and device TLS stay in the worker; browser storage persists sign-in.
package main

import (
	"context"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall/js"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/headack"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type request struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	// bytes is the request's second argument: data to sign, as a Uint8Array.
	bytes []byte
}

// signature is returned to the page as a Uint8Array, never as a string.
type signature []byte

type bridge struct {
	auth            *browserauth.Session
	initialized     bool
	mu              sync.Mutex
	conn            *grpcclient.AgentConnection
	life            context.Context
	close           context.CancelFunc
	logsCancel      context.CancelFunc
	telemetryCancel context.CancelFunc
	shellCancel     context.CancelFunc
	shell           agentpb.WendyShellService_HostShellClient
}

func send(v any) {
	data, _ := json.Marshal(v)
	js.Global().Call("postMessage", js.Global().Get("JSON").Call("parse", string(data)))
}
func event(kind string, data any) { send(map[string]any{"event": kind, "data": data}) }

func main() {
	_ = os.Setenv("WENDY_TLS_SESSION_STORE", "off")
	b := &bridge{auth: &browserauth.Session{Client: &http.Client{Transport: authProxyTransport{}}, Store: browserCredentialStore{}, Pending: browserPendingStore{}}}
	callback := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 || len(args) > 2 {
			return nil
		}
		var r request
		if json.Unmarshal([]byte(args[0].String()), &r) != nil {
			return nil
		}
		if len(args) == 2 && args[1].InstanceOf(js.Global().Get("Uint8Array")) {
			r.bytes = make([]byte, args[1].Length())
			js.CopyBytesToGo(r.bytes, args[1])
		}
		go func() {
			value, err := b.handle(r)
			if sig, ok := value.(signature); ok && err == nil {
				buf := js.Global().Get("Uint8Array").New(len(sig))
				js.CopyBytesToJS(buf, sig)
				js.Global().Call("postMessage", js.ValueOf(map[string]any{"id": r.ID, "result": map[string]any{"signature": buf}}))
			} else if refusal := (*registrycrypto.Refusal)(nil); errors.As(err, &refusal) {
				send(map[string]any{"id": r.ID, "error": err.Error(), "code": refusal.Code})
			} else if err != nil {
				send(map[string]any{"id": r.ID, "error": err.Error()})
			} else {
				send(map[string]any{"id": r.ID, "result": value})
			}
		}()
		return nil
	})
	js.Global().Set("wendyRequest", callback)
	send(map[string]any{"ready": true})
	select {}
}

func (b *bridge) handle(r request) (any, error) {
	if r.Method == "init" {
		// A deployment's page pins its services. They are called directly, so
		// the dev dashboard's same-origin auth proxy is not involved.
		// SECURITY: the page is this worker's origin and trust domain: it picks the worker script, and saved sign-ins live in its IndexedDB, so a hostile page needs no init to misuse them. Validate holds the services to HTTPS and fixed paths; a host allowlist would break self-hosted deployments. Records from another auth host do not restore (issuer check), and init runs once.
		var settings browserauth.Settings
		if err := json.Unmarshal(r.Params, &settings); err != nil {
			return nil, err
		}
		if err := settings.Validate(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.initialized {
			return nil, errors.New("The Wendy client is already initialized")
		}
		b.initialized = true
		b.auth = &browserauth.Session{Settings: &settings, Client: &http.Client{}, Store: browserCredentialStore{}, Pending: browserPendingStore{}}
		return true, nil
	}
	// The console builds postbox-relayed payloads itself; this gives it the
	// CLI's validity rule (default 60 days, at most 365) for their valid_until.
	if r.Method == "valid-until" {
		var p struct {
			ValidForSeconds int64 `json:"validForSeconds"`
		}
		if len(r.Params) > 0 {
			if err := json.Unmarshal(r.Params, &p); err != nil {
				return nil, err
			}
		}
		// Bounded before the multiply, which would wrap; a non-integer fails
		// to decode into int64.
		if p.ValidForSeconds < 0 || p.ValidForSeconds > int64(cloudrequest.MaxValidity/time.Second) {
			return nil, fmt.Errorf("validForSeconds %d is outside 0 to 365 days", p.ValidForSeconds)
		}
		until, err := cloudrequest.ValidUntil(time.Now(), time.Duration(p.ValidForSeconds)*time.Second)
		if err != nil {
			return nil, err
		}
		return map[string]any{"seconds": until.Unix()}, nil
	}
	// SECURITY: signing raw bytes is the approved console design (sem, 2026-10-19 22:55): the console builds its JWS, DPoP and management-request inputs, which verifiers check byte for byte, so no prefix can be added. Only same-origin script reaches this worker; it can use the key, never export it.
	if r.Method == "credential" || r.Method == "sign" {
		var p org
		if len(r.Params) > 0 {
			if err := json.Unmarshal(r.Params, &p); err != nil {
				return nil, err
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if r.Method == "sign" {
			if len(r.bytes) == 0 {
				return nil, errors.New("Nothing to sign")
			}
			_, key, err := b.operator(ctx, p, false)
			if err != nil {
				return nil, err
			}
			sig, err := key.Sign(rand.Reader, r.bytes, &mldsa.Options{})
			return signature(sig), err
		}
		return b.credential(ctx, p)
	}
	if strings.HasPrefix(r.Method, "registry-") || strings.HasPrefix(r.Method, "lte-") || strings.HasPrefix(r.Method, "secret-") {
		return b.registry(r)
	}
	// The console's signed-ack staleness alarm (WDY-3999): the page pins the
	// platform root and keeps the returned ack per device, passing it back as
	// kept on the next read.
	if r.Method == "head-ack-verify" {
		var p struct {
			Response       []byte      `json:"response"`
			RootDER        []byte      `json:"rootDER"`
			Device         string      `json:"device"`
			OrganizationID string      `json:"organizationId"`
			Kept           headack.Ack `json:"kept"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		root, err := x509.ParseCertificate(p.RootDER)
		if err != nil {
			return nil, err
		}
		var resp cloudpbv2.GetLastHeadAckResponse
		if err := proto.Unmarshal(p.Response, &resp); err != nil {
			return nil, err
		}
		return headack.Verify(&resp, root, p.Device, p.OrganizationID, p.Kept)
	}
	if strings.HasPrefix(r.Method, "shell-") {
		return nil, errors.New("Shell access is disabled in the browser client")
	}
	if r.Method == "mesh-topology" {
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		if p.ID == "cli://local" {
			return browserauth.LocalCLIUnavailable(), nil
		}
		if js.Global().Get("location").Get("origin").String() != "http://localhost:5173" {
			return nil, errors.New("Local observations require the local browser relay")
		}
		return b.auth.MeshTopology(context.Background(), p.ID, localBrowserCloudDial, &http.Client{Transport: authProxyTransport{}, Timeout: 12 * time.Second}), nil
	}
	if r.Method == "cloud-connect" {
		if b.auth.Settings == nil && js.Global().Get("location").Get("origin").String() != "http://localhost:5173" {
			return nil, errors.New("Cloud sessions require the local browser relay")
		}
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.close != nil {
			b.close()
		}
		if b.conn != nil {
			b.conn.Close()
			b.conn = nil
		}
		life, stop := context.WithCancel(context.Background())
		ctx, cancel := context.WithTimeout(life, 35*time.Second)
		defer cancel()
		httpClient := &http.Client{Timeout: 15 * time.Second}
		if b.auth.Settings == nil {
			httpClient.Transport = authProxyTransport{}
		}
		conn, err := b.auth.ConnectDevice(ctx, p.ID, b.browserCloudDial, httpClient)
		if err != nil {
			stop()
			return nil, err
		}
		_, err = conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
		if err != nil {
			stop()
			conn.Close()
			return nil, fmt.Errorf("Connecting to cloud device: %w", err)
		}
		b.conn, b.life, b.close = conn, life, stop
		return true, nil
	}
	if r.Method == "cloud-discover" || r.Method == "mesh-discover" {
		// The local relay has a fixed TLS-verified upstream. Never send the session
		// token to a caller-supplied relay URL.
		if b.auth.Settings == nil && js.Global().Get("location").Get("origin").String() != "http://localhost:5173" {
			return nil, errors.New("Cloud discovery currently requires the local browser relay")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assets, err := b.auth.DiscoverFiltered(ctx, b.browserCloudDial, r.Method == "cloud-discover")
		profile := b.auth.Profile()
		if profile.Subject != "" {
			event("auth-profile", profile)
		}
		if err != nil {
			return nil, err
		}
		result := []json.RawMessage{}
		for _, asset := range assets {
			result = append(result, json.RawMessage(protojson.Format(asset)))
		}
		return result, nil
	}
	if strings.HasPrefix(r.Method, "auth-") {
		var p struct {
			Email    string `json:"email"`
			Redirect string `json:"redirect"`
			Code     string `json:"code"`
			State    string `json:"state"`
			Issuer   string `json:"issuer"`
			Refresh  bool   `json:"refresh"`
			Pending  string `json:"pending"`
			Error    string `json:"error"`
			// DeferCertificate makes auth-redirect-complete answer with the
			// credential before the certificate exists; auth-certificate waits for it.
			DeferCertificate bool `json:"deferCertificate"`
			Retry            bool `json:"retry"`
			// PrepareKey makes auth-redirect-begin generate the operator key and
			// keep it with the pending sign-in.
			PrepareKey bool `json:"prepareKey"`
			org
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		switch r.Method {
		case "auth-restore":
			if p.Tenant != "" {
				if err := selectOrg(p.org); err != nil {
					return nil, err
				}
			}
			if p.Refresh {
				return b.auth.RestoreRotated(ctx)
			}
			return b.auth.Restore(ctx)
		case "auth-signout":
			// With no tenant, every organization signs out.
			if p.Tenant == "" || p.Tenant == b.auth.Profile().Tenant {
				if err := b.auth.SignOut(ctx); err != nil {
					return nil, err
				}
			}
			if _, err := storageCall("forget", p.Tenant); err != nil {
				return nil, fmt.Errorf("Could not remove saved sign-in: %w", err)
			}
			return true, nil
		case "auth-id-token-hint":
			// For the issuer's logout: read it before auth-signout forgets it.
			return b.auth.IDTokenHint(), nil
		case "auth-redirect-begin":
			if p.PrepareKey {
				return b.auth.BeginRedirectWithKey(ctx, p.Email, p.Issuer, p.Redirect)
			}
			return b.auth.BeginRedirect(ctx, p.Email, p.Issuer, p.Redirect)
		case "auth-redirect-complete":
			callback := browserauth.RedirectCallback{Pending: p.Pending, Redirect: p.Redirect, Code: p.Code, State: p.State, Issuer: p.Issuer, Error: p.Error}
			if !p.DeferCertificate {
				return b.auth.CompleteRedirect(ctx, callback)
			}
			profile, err := b.auth.CompleteRedirectBeforeCertificate(ctx, callback)
			if err != nil {
				return nil, err
			}
			return b.credential(ctx, org{Tenant: profile.Tenant, Subject: profile.Subject})
		case "auth-certificate":
			// Answers with the full credential once the certificate is stored.
			profile, err := b.auth.Certificate(ctx, p.Retry)
			if err != nil {
				return nil, err
			}
			return b.credential(ctx, org{Tenant: profile.Tenant, Subject: profile.Subject})
		case "auth-redirect-cancel":
			return true, b.auth.CancelRedirect(p.Pending)
		case "auth-begin":
			return b.auth.Begin(ctx, p.Email, p.Issuer, p.Redirect)
		case "auth-complete":
			return b.auth.Complete(ctx, p.Code, p.State, p.Issuer)
		}
		return nil, errors.New("Unknown authentication action")
	}

	if r.Method == "connect" {
		return nil, errors.New("Direct certificate connections are disabled; sign in with Wendy")
	}
	if r.Method == "disconnect" {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.close != nil {
			b.close()
		}
		if b.conn != nil {
			_ = b.conn.Close()
			b.conn = nil
		}
		return true, nil
	}
	b.mu.Lock()
	conn, life := b.conn, b.life
	b.mu.Unlock()
	if conn == nil {
		return nil, errors.New("Connect to a device first")
	}
	ctx, cancel := context.WithTimeout(life, 30*time.Second)
	defer cancel()
	var p struct {
		App   string   `json:"app"`
		Image string   `json:"image"`
		Env   []string `json:"env"`
		Data  string   `json:"data"`
		Rows  uint32   `json:"rows"`
		Cols  uint32   `json:"cols"`
	}
	if len(r.Params) > 0 {
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
	}
	switch r.Method {
	case "telemetry-stop":
		b.mu.Lock()
		if b.telemetryCancel != nil {
			b.telemetryCancel()
		}
		if b.logsCancel != nil {
			b.logsCancel()
		}
		b.mu.Unlock()
		return true, nil
	case "metrics", "traces":
		b.mu.Lock()
		if b.telemetryCancel != nil {
			b.telemetryCancel()
		}
		streamCtx, stop := context.WithCancel(life)
		b.telemetryCancel = stop
		b.mu.Unlock()
		last := int32(20)
		if r.Method == "metrics" {
			req := &agentpb.StreamMetricsRequest{LastN: &last}
			if p.App != "" {
				req.AppName = &p.App
			}
			stream, err := conn.TelemetryService.StreamMetrics(streamCtx, req)
			if err != nil {
				stop()
				return nil, err
			}
			go func() {
				defer stop()
				for {
					msg, err := stream.Recv()
					if err != nil {
						if streamCtx.Err() == nil {
							event("metrics-error", err.Error())
						}
						return
					}
					event("metrics", json.RawMessage(protojson.Format(msg)))
				}
			}()
		} else {
			req := &agentpb.StreamTracesRequest{LastN: &last}
			if p.App != "" {
				req.AppName = &p.App
			}
			stream, err := conn.TelemetryService.StreamTraces(streamCtx, req)
			if err != nil {
				stop()
				return nil, err
			}
			go func() {
				defer stop()
				for {
					msg, err := stream.Recv()
					if err != nil {
						if streamCtx.Err() == nil {
							event("traces-error", err.Error())
						}
						return
					}
					event("traces", json.RawMessage(protojson.Format(msg)))
				}
			}()
		}
		return true, nil
	case "snapshot":
		v, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
		if err != nil {
			return nil, err
		}
		result := map[string]any{"version": json.RawMessage(protojson.Format(v)), "apps": []json.RawMessage{}}
		warnings := []string{}
		apps := []json.RawMessage{}
		stream, err := conn.ContainerService.ListContainers(ctx, &agentpb.ListContainersRequest{})
		if err == nil {
			for {
				item, e := stream.Recv()
				if e == io.EOF {
					break
				}
				if e != nil {
					err = e
					break
				}
				if item.Container != nil {
					apps = append(apps, json.RawMessage(protojson.Format(item.Container)))
				}
			}
		}
		if err != nil {
			warnings = append(warnings, "Applications: "+err.Error())
		}
		result["apps"] = apps
		stats, err := conn.ContainerService.GetResourceStats(ctx, &agentpb.GetResourceStatsRequest{})
		if err == nil {
			result["stats"] = json.RawMessage(protojson.Format(stats))
		} else {
			warnings = append(warnings, "Resource metrics: "+err.Error())
		}
		result["warnings"] = warnings
		return result, nil
	case "start", "restart":
		if p.App == "" {
			return nil, errors.New("App name is required")
		}
		if r.Method == "restart" {
			if _, err := conn.ContainerService.StopContainer(ctx, &agentpb.StopContainerRequest{AppName: p.App}); err != nil {
				return nil, err
			}
		}
		stream, err := conn.ContainerService.StartContainer(ctx, &agentpb.StartContainerRequest{AppName: p.App})
		if err != nil {
			return nil, err
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				return nil, err
			}
			if msg.GetStarted() != nil {
				return true, nil
			}
		}
	case "stop":
		if p.App == "" {
			return nil, errors.New("App name is required")
		}
		_, err := conn.ContainerService.StopContainer(ctx, &agentpb.StopContainerRequest{AppName: p.App})
		return true, err
	case "create":
		if p.App == "" || p.Image == "" {
			return nil, errors.New("App name and image are required")
		}
		_, err := conn.ContainerService.CreateContainer(ctx, &agentpb.CreateContainerRequest{AppName: p.App, ImageName: p.Image, Env: p.Env})
		return true, err
	case "logs":
		b.mu.Lock()
		if b.logsCancel != nil {
			b.logsCancel()
		}
		streamCtx, stop := context.WithCancel(life)
		b.logsCancel = stop
		b.mu.Unlock()
		last := int32(100)
		req := &agentpb.StreamLogsRequest{LastN: &last}
		if p.App != "" {
			req.AppName = &p.App
		}
		stream, err := conn.TelemetryService.StreamLogs(streamCtx, req)
		if err != nil {
			stop()
			return nil, err
		}
		go func() {
			defer stop()
			for {
				msg, err := stream.Recv()
				if err != nil {
					if streamCtx.Err() == nil {
						event("logs-error", err.Error())
					}
					return
				}
				event("logs", json.RawMessage(protojson.Format(msg)))
			}
		}()
		return true, nil
	case "logs-stop":
		b.mu.Lock()
		if b.logsCancel != nil {
			b.logsCancel()
		}
		b.mu.Unlock()
		return true, nil
	case "shell-open":
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.shellCancel != nil {
			b.shellCancel()
		}
		streamCtx, stop := context.WithCancel(life)
		b.shellCancel = stop
		s, err := conn.ShellService.HostShell(streamCtx)
		if err != nil {
			stop()
			return nil, err
		}
		if p.Cols == 0 {
			p.Cols = 100
		}
		if p.Rows == 0 {
			p.Rows = 30
		}
		err = s.Send(&agentpb.HostShellRequest{RequestType: &agentpb.HostShellRequest_Start_{Start: &agentpb.HostShellRequest_Start{TermSize: &agentpb.WindowSize{Rows: p.Rows, Cols: p.Cols}}}})
		if err != nil {
			stop()
			return nil, err
		}
		b.shell = s
		go func() {
			defer stop()
			for {
				msg, err := s.Recv()
				if err != nil {
					if streamCtx.Err() == nil {
						event("shell-exit", err.Error())
					}
					return
				}
				switch v := msg.ResponseType.(type) {
				case *agentpb.HostShellResponse_StdoutData:
					event("shell-data", v.StdoutData)
				case *agentpb.HostShellResponse_ExitCode:
					event("shell-exit", fmt.Sprintf("Shell exited with code %d", v.ExitCode))
				}
			}
		}()
		return true, nil
	case "shell-input", "shell-resize", "shell-close":
		b.mu.Lock()
		defer b.mu.Unlock()
		if r.Method == "shell-close" {
			if b.shellCancel != nil {
				b.shellCancel()
			}
			b.shell = nil
			return true, nil
		}
		if b.shell == nil {
			return nil, errors.New("Open a terminal session first")
		}
		if r.Method == "shell-input" {
			return true, b.shell.Send(&agentpb.HostShellRequest{RequestType: &agentpb.HostShellRequest_StdinData{StdinData: []byte(p.Data)}})
		}
		return true, b.shell.Send(&agentpb.HostShellRequest{RequestType: &agentpb.HostShellRequest_Resize{Resize: &agentpb.WindowSize{Rows: p.Rows, Cols: p.Cols}}})
	default:
		return nil, fmt.Errorf("Unknown operation %q", r.Method)
	}
}

// Only HTTP transport crosses the same-origin proxy. DPoP signs the original
// upstream URL; operator keys never leave this worker.
type authProxyTransport struct{}

func (authProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	target := req.URL.String()
	origin := js.Global().Get("location").Get("origin").String()
	proxy, err := url.Parse(origin + "/api/wendy-auth?url=" + url.QueryEscape(target))
	if err != nil {
		return nil, err
	}
	clone.URL = proxy
	clone.Host = ""
	return http.DefaultTransport.RoundTrip(clone)
}

// IndexedDB operations execute inside this worker, never in the UI thread.
// The operator key crosses into JS only as a Uint8Array for WebCrypto to wrap
// or unwrap, and is zeroed on both sides once copied; never as a string.
type browserCredentialStore struct{}

func storageCall(method string, args ...any) (js.Value, error) {
	return browserStorageCall("wendyCredentials", "credential storage", method, args...)
}

// label names the store in errors: a stale wendy-credentials.js can lack
// wendyPending while saved credentials still work.
func browserStorageCall(name, label, method string, args ...any) (js.Value, error) {
	store := js.Global().Get(name)
	if store.IsUndefined() || store.IsNull() {
		return js.Undefined(), errors.New("Browser " + label + " is unavailable")
	}
	type result struct {
		value js.Value
		err   error
	}
	done := make(chan result, 1)
	success := js.FuncOf(func(_ js.Value, args []js.Value) any {
		value := js.Undefined()
		if len(args) > 0 {
			value = args[0]
		}
		done <- result{value: value}
		return nil
	})
	failure := js.FuncOf(func(_ js.Value, args []js.Value) any {
		message := "Browser could not access " + label
		if len(args) > 0 && args[0].Type() == js.TypeObject {
			if cause := args[0].Get("message"); cause.Type() == js.TypeString {
				message += ": " + cause.String()
			}
		}
		done <- result{err: errors.New(message)}
		return nil
	})
	store.Call(method, args...).Call("then", success, failure)
	r := <-done
	success.Release()
	failure.Release()
	return r.value, r.err
}

// Pending bytes never cross postMessage or become a JS string.
type browserPendingStore struct{}

func (browserPendingStore) Put(handle string, record []byte) error {
	buf := js.Global().Get("Uint8Array").New(len(record))
	js.CopyBytesToJS(buf, record)
	defer buf.Call("fill", 0)
	_, err := browserStorageCall("wendyPending", "pending sign-in storage", "put", handle, buf)
	return err
}
func (browserPendingStore) Take(handle string) ([]byte, error) {
	value, err := browserStorageCall("wendyPending", "pending sign-in storage", "take", handle)
	if err != nil || value.IsUndefined() {
		return nil, err
	}
	if !value.InstanceOf(js.Global().Get("Uint8Array")) {
		return nil, errors.New("Invalid pending sign-in storage result")
	}
	defer value.Call("fill", 0)
	if value.Length() > browserauth.MaxRedirectRecord {
		return nil, errors.New("Pending sign-in record is too large")
	}
	record := make([]byte, value.Length())
	js.CopyBytesToGo(record, value)
	return record, nil
}
func (browserPendingStore) Delete(handle string) error {
	_, err := browserStorageCall("wendyPending", "pending sign-in storage", "delete", handle)
	return err
}

func (browserCredentialStore) Load() ([]byte, error) {
	value, err := storageCall("load")
	if err != nil || value.Type() != js.TypeString {
		return nil, err
	}
	return []byte(value.String()), nil
}

// Save would put the key into JS as part of a string; Session uses SaveWrapped.
func (browserCredentialStore) Save([]byte) error {
	return errors.New("The operator key must be saved wrapped")
}
func (browserCredentialStore) SaveWrapped(session, seed []byte, aad string) error {
	buf := js.Global().Get("Uint8Array").New(len(seed))
	js.CopyBytesToJS(buf, seed)
	defer buf.Call("fill", 0)
	_, err := storageCall("saveWrapped", string(session), buf, aad)
	return err
}
func (browserCredentialStore) LoadKey(aad string) ([]byte, error) {
	value, err := storageCall("loadKey", aad)
	if err != nil {
		return nil, err
	}
	if !value.InstanceOf(js.Global().Get("Uint8Array")) {
		return nil, errors.New("Browser returned no operator key")
	}
	defer value.Call("fill", 0)
	seed := make([]byte, value.Length())
	js.CopyBytesToGo(seed, value)
	return seed, nil
}
func (browserCredentialStore) Clear() error { _, err := storageCall("clear"); return err }

// org names one organization's saved sign-in. Tenant alone selects the most
// recent operator signed in to it.
type org struct {
	Tenant  string `json:"tenant"`
	Subject string `json:"subject"`
}

func selectOrg(o org) error {
	if o.Tenant == "" || strings.Contains(o.Tenant, ":") || strings.Contains(o.Subject, ":") {
		return errors.New("Invalid organization")
	}
	_, err := storageCall("select", o.Tenant, o.Subject)
	return err
}

// savedRecord reads the fields of browserauth's saved session that the page's
// own signer needs. browserauth writes it; the shell only reads it.
type savedRecord struct {
	Certificate config.CertificateInfo `json:"certificate"`
	Tokens      struct {
		Access string `json:"access_token"`
	} `json:"tokens"`
	Profile browserauth.Profile `json:"profile"`
}

// operator returns the selected organization's saved sign-in and its operator
// key. The first use in this worker, a change of organization, and (when fresh
// is set) a cloud token with under a minute left all go through Restore, which
// validates the record and refreshes the token. The seed is never returned.
func (b *bridge) operator(ctx context.Context, o org, fresh bool) (savedRecord, *mldsa.PrivateKey, error) {
	// A sign-in whose certificate is pending is not saved yet: it signs with its
	// in-memory key and has no chain, so only reads and DPoP proofs work.
	if profile, access, signer, ok := b.auth.Unsaved(o.Tenant, o.Subject); ok {
		key, ok := signer.(*mldsa.PrivateKey)
		if !ok {
			return savedRecord{}, nil, errors.New("Operator key is not ML-DSA-65")
		}
		saved := savedRecord{Profile: profile}
		saved.Tokens.Access = access
		return saved, key, nil
	}
	current := b.auth.Profile()
	if o.Tenant != "" && (o.Tenant != current.Tenant || o.Subject != "" && o.Subject != current.Subject) {
		if err := selectOrg(o); err != nil {
			return savedRecord{}, nil, err
		}
	}
	load := func() (savedRecord, error) {
		var saved savedRecord
		raw, err := browserCredentialStore{}.Load()
		if err == nil {
			err = json.Unmarshal(raw, &saved)
		}
		return saved, err
	}
	saved, err := load()
	expires, _ := time.Parse(time.RFC3339, saved.Profile.Expires)
	if err != nil || current.Subject == "" || saved.Profile.Tenant != current.Tenant || saved.Profile.Subject != current.Subject || fresh && time.Until(expires) < time.Minute {
		profile, err := b.auth.Restore(ctx)
		if err != nil {
			return savedRecord{}, nil, err
		}
		if profile == nil {
			return savedRecord{}, nil, errors.New("Sign in with Wendy first")
		}
		if saved, err = load(); err != nil {
			return savedRecord{}, nil, err
		}
	}
	// Another tab may have rotated the token since, so only the identity must match.
	signedIn := b.auth.Profile()
	if saved.Profile.Tenant != signedIn.Tenant || saved.Profile.Subject != signedIn.Subject || o.Tenant != "" && saved.Profile.Tenant != o.Tenant {
		return savedRecord{}, nil, errors.New("Sign in with Wendy first")
	}
	seed, err := browserCredentialStore{}.LoadKey("operator-key:" + saved.Profile.Tenant + ":" + saved.Profile.Subject)
	if err != nil {
		return savedRecord{}, nil, errors.New("Saved operator key is invalid. Sign in again")
	}
	defer clear(seed)
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return savedRecord{}, nil, errors.New("Saved operator key is invalid. Sign in again")
	}
	block, _ := pem.Decode([]byte(saved.Certificate.PemCertificate))
	if block == nil {
		return savedRecord{}, nil, errors.New("Saved certificate is invalid. Sign in again")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return savedRecord{}, nil, errors.New("Saved certificate is invalid. Sign in again")
	}
	want, _ := x509.MarshalPKIXPublicKey(key.Public())
	got, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil || string(want) != string(got) {
		return savedRecord{}, nil, errors.New("Saved certificate does not match the operator. Sign in again")
	}
	if err := clockskew.Window("saved certificate", leaf.NotBefore, leaf.NotAfter, time.Now()); err != nil {
		return savedRecord{}, nil, fmt.Errorf("%w. If this computer's clock is right, sign in again", err)
	}
	return saved, key, nil
}

// credential is the selected organization's public sign-in for the page: the
// profile, Cloud token, public key and certificate chain (empty while pending).
func (b *bridge) credential(ctx context.Context, o org) (any, error) {
	saved, key, err := b.operator(ctx, o, true)
	if err != nil {
		return nil, err
	}
	jwk, alg, err := cloudrequest.OperatorPublicJWK(key)
	if err != nil {
		return nil, err
	}
	chain := [][]byte{}
	for _, raw := range []string{saved.Certificate.PemCertificate, saved.Certificate.PemCertificateChain} {
		for rest := []byte(raw); ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			chain = append(chain, block.Bytes)
		}
	}
	return map[string]any{"profile": saved.Profile, "algorithm": alg, "chainDER": chain, "accessToken": saved.Tokens.Access, "publicJWK": jwk}, nil
}

// registry runs the encrypted-registry operations for the console (T8) with
// the registrycrypto calls the CLI makes. This browser's registry key never
// leaves the worker; the content and deployment keys are the page's.
// registry-key returns the RegisterEncryptionKeyRequest payload for the page
// to sign (x5c) and send, as the CLI does; rotate replaces the key.
// Served keys and reports are verified against the CA certificates of the
// signed-in operator's own chain, never against anything the page passes.
func (b *bridge) registry(r request) (any, error) {
	var p struct {
		org
		Rotate             bool                     `json:"rotate"`
		Wrap               registrycrypto.Wrap      `json:"wrap"`
		Sealed             registrycrypto.SealedKey `json:"sealed"`
		RecipientPublicKey []byte                   `json:"recipientPublicKey"`
		Key                []byte                   `json:"key"`
		DeploymentKey      []byte                   `json:"deploymentKey"`
		Enc                []byte                   `json:"enc"`
		Nonce              []byte                   `json:"nonce"`
		Ciphertext         []byte                   `json:"ciphertext"`
		// Sessions and LTE (WDY-4375 subset, WDY-4690).
		MachineName   string               `json:"machineName"`
		KeyID         string               `json:"keyId"`
		Response      []byte               `json:"response"`
		KeptRoots     map[string]string    `json:"keptRoots"`
		Device        string               `json:"device"`
		IntentID      string               `json:"intentId"`
		Revision      int32                `json:"revision"`
		ReaderKeyIDs  []string             `json:"readerKeyIds"`
		Recipients    []byte               `json:"recipients"`
		FactorySecret *cloudpbv2.SecretRef `json:"factorySecret"`
		SecretWrite   struct {
			AppID string `json:"appId"`
			Name  string `json:"name"`
		} `json:"secretWrite"`
		WrapsResponse []byte `json:"wrapsResponse"`
		ReplaceModem  bool   `json:"replaceModem"`
		ValidUntil    int64  `json:"validUntil"`
		// App secrets (WDY-4691).
		secretParams
	}
	if len(r.Params) > 0 {
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
	}
	switch r.Method {
	case "registry-wrap":
		enc, ciphertext, err := p.Wrap.Seal(p.RecipientPublicKey, p.Key)
		return map[string]any{"enc": enc, "ciphertext": ciphertext}, err
	case "registry-seal":
		nonce, ciphertext, err := p.Sealed.Seal(p.DeploymentKey, p.Key)
		return map[string]any{"nonce": nonce, "ciphertext": ciphertext}, err
	case "registry-open":
		key, err := p.Sealed.Open(p.DeploymentKey, p.Nonce, p.Ciphertext)
		return map[string]any{"key": key}, err
	case "registry-key", "registry-key-prepare", "registry-unwrap", "registry-recipients", "registry-approve", "lte-intent", "lte-status", "lte-recovery-open", "secret-set", "secret-verify", "secret-grant":
	default:
		return nil, fmt.Errorf("Unknown operation %q", r.Method)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	saved, _, err := b.operator(ctx, p.org, false)
	if err != nil {
		return nil, err
	}
	if r.Method == "registry-recipients" || r.Method == "registry-approve" || r.Method == "lte-intent" {
		return sessionOp(r.Method, saved, p.KeyID, p.Response, p.Recipients, p.KeptRoots, lteIntentParams{
			Device: p.Device, IntentID: p.IntentID, Revision: p.Revision, ReaderKeyIDs: p.ReaderKeyIDs,
			FactorySecret: p.FactorySecret, SecretWrite: &cloudpbv2.DeviceSecretWriteGrant{AppId: p.SecretWrite.AppID, Name: p.SecretWrite.Name}, ReplaceModem: p.ReplaceModem, ValidUntil: p.ValidUntil,
		})
	}
	if r.Method == "lte-status" {
		return browserLTEStatus(saved, p.Device, p.Response)
	}
	prepare := r.Method == "registry-key-prepare"
	if prepare && (len(p.MachineName) > registrycrypto.MaxMachineName || !utf8.ValidString(p.MachineName)) {
		return nil, errors.New("Machine name must be at most 64 bytes of text")
	}
	create := r.Method == "registry-key" || prepare
	priv, err := browserRegistryKey(saved.Profile, create, create && p.Rotate)
	if err != nil {
		return nil, err
	}
	switch r.Method {
	case "registry-unwrap":
		key, err := p.Wrap.Open(priv, p.Enc, p.Ciphertext)
		return map[string]any{"key": key}, err
	case "lte-recovery-open", "secret-set", "secret-verify", "secret-grant":
		audience := registrycrypto.BrokerAudience
		if b.auth.Settings != nil && b.auth.Settings.BrokerAudience != "" {
			audience = b.auth.Settings.BrokerAudience
		}
		if r.Method == "lte-recovery-open" {
			return browserLTERecovery(saved, priv, audience, p.Device, p.Response, p.WrapsResponse)
		}
		return secretOp(r.Method, saved, priv, audience, p.Response, p.Recipients, p.ReaderKeyIDs, p.secretParams)
	}
	reg, err := browserRegistryRegistration(saved.Profile, priv, prepare, p.Rotate, p.MachineName)
	if err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(reg)
	return map[string]any{"keyId": registrycrypto.KeyID(priv.PublicKey().Bytes()), "payload": payload}, err
}

// Approval preparation is opt-in because it changes how recipients recognize the key.
func browserRegistryRegistration(p browserauth.Profile, priv hpke.PrivateKey, prepare, rotate bool, machineName string) (*cloudpbv2.RegisterEncryptionKeyRequest, error) {
	reg := registrycrypto.Registration(p.Tenant, priv.PublicKey())
	if prepare {
		approval, err := browserApprovalKey(p, true, rotate)
		if err != nil {
			return nil, err
		}
		reg.ApprovalPublicKey, reg.MachineName = approval.PublicKey().Bytes(), machineName
	}
	return reg, nil
}

// browserRegistryKey loads this browser's registry key for the signed-in
// operator, wrapped like the operator seed. create generates one when none is
// saved; rotate always does.
func browserRegistryKey(p browserauth.Profile, create, rotate bool) (hpke.PrivateKey, error) {
	raw, err := browserSessionKey(p, "registry", create, rotate, func() ([]byte, error) {
		priv, err := registrycrypto.KEM.GenerateKey()
		if err != nil {
			return nil, err
		}
		return priv.Bytes()
	})
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return registrycrypto.KEM.NewPrivateKey(raw)
}

// browserApprovalKey is the session's ML-DSA-65 approval key (WDY-4375),
// kept beside the registry key with the same lifetime.
func browserApprovalKey(p browserauth.Profile, create, rotate bool) (*mldsa.PrivateKey, error) {
	seed, err := browserSessionKey(p, "approval", create, rotate, func() ([]byte, error) {
		seed := make([]byte, mldsa.PrivateKeySize)
		_, err := rand.Read(seed)
		return seed, err
	})
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	return mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
}

// sessionKeyLabel names one account's session keys: auth issuer
// (environment), tenant and subject. Keys survive sign-out (WDY-4375) and are
// never served under another label.
func sessionKeyLabel(p browserauth.Profile) (string, error) {
	for _, f := range []string{p.Issuer, p.Tenant, p.Subject} {
		if f == "" || strings.ContainsAny(f, "\n") {
			return "", errors.New("Saved sign-in has no complete identity. Sign in again")
		}
	}
	return "session-key\n" + p.Issuer + "\n" + p.Tenant + "\n" + p.Subject, nil
}

func browserSessionKey(p browserauth.Profile, kind string, create, rotate bool, generate func() ([]byte, error)) ([]byte, error) {
	label, err := sessionKeyLabel(p)
	if err != nil {
		return nil, err
	}
	load := func(method string, args ...any) ([]byte, error) {
		value, err := storageCall(method, args...)
		if err != nil || !value.InstanceOf(js.Global().Get("Uint8Array")) {
			return nil, err
		}
		defer value.Call("fill", 0)
		raw := make([]byte, value.Length())
		js.CopyBytesToGo(raw, value)
		return raw, nil
	}
	save := func(raw []byte) error {
		buf := js.Global().Get("Uint8Array").New(len(raw))
		js.CopyBytesToJS(buf, raw)
		defer buf.Call("fill", 0)
		_, err := storageCall("saveSessionKey", label, buf, kind)
		return err
	}
	if !rotate {
		raw, err := load("loadSessionKey", label, kind)
		if err != nil {
			return nil, err
		}
		if raw == nil {
			// A key saved in the sign-in record before the per-account store,
			// by this same account (issuer included): moved, then removed
			// from the record once the key store holds it.
			aad := "operator-key:" + p.Tenant + ":" + p.Subject
			if raw, err = load("loadRegistryKey", aad, kind, p.Issuer); err != nil {
				return nil, err
			}
			if raw != nil {
				if err := save(raw); err != nil {
					clear(raw)
					return nil, err
				}
				if _, err := storageCall("dropRegistryKey", aad, kind); err != nil {
					clear(raw)
					return nil, err
				}
			}
		}
		if raw != nil {
			return raw, nil
		}
		if !create {
			return nil, &registrycrypto.Refusal{Code: "no-registry-key", Text: "This browser has no registry key yet"}
		}
	}
	raw, err := generate()
	if err != nil {
		return nil, err
	}
	if err := save(raw); err != nil {
		clear(raw)
		return nil, err
	}
	return raw, nil
}

// Only Wendy public HTTPS endpoints are eligible for the broker relay.
func (b *bridge) browserCloudDial(ctx context.Context, endpoint string) (net.Conn, error) {
	if b.auth.Settings != nil {
		target, err := b.auth.Settings.WebSocketURL(endpoint)
		if err != nil {
			return nil, err
		}
		ws, _, err := websocket.Dial(ctx, target, nil)
		if err != nil {
			return nil, err
		}
		return &browserTransportConn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary)}, nil
	}
	return localBrowserCloudDial(ctx, endpoint)
}

func localBrowserCloudDial(ctx context.Context, endpoint string) (net.Conn, error) {
	path := "/cloud"
	if endpoint != "api.dev.wendy.sh:443" {
		target, err := cloudrelay.BrowserBrokerTarget(endpoint)
		if err != nil {
			return nil, err
		}
		path = "/broker?endpoint=" + url.QueryEscape(target)
	}
	ws, _, err := websocket.Dial(ctx, "ws://127.0.0.1:8788"+path, nil)
	if err != nil {
		return nil, err
	}
	return websocket.NetConn(ctx, ws, websocket.MessageBinary), nil
}

// The hosted relay caps each binary message at 1 MiB. Preserve the byte stream
// while bounding individual WebSocket writes, including large gRPC messages.
type browserTransportConn struct {
	net.Conn
	writeMu sync.Mutex
}

func (c *browserTransportConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	total := 0
	for len(p) > 0 {
		chunk := p[:min(len(p), 1<<20)]
		n, err := c.Conn.Write(chunk)
		total += n
		if err != nil {
			return total, err
		}
		if n != len(chunk) {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

// sessionTrust is the signed-in operator's principal and the CA certificates
// of its own saved chain, the only anchors served keys and reports verify to.
func sessionTrust(saved savedRecord) (string, []*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(saved.Certificate.PemCertificate))
	if block == nil {
		return "", nil, errors.New("Saved certificate is invalid. Sign in again")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", nil, errors.New("Saved certificate is invalid. Sign in again")
	}
	me, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return "", nil, errors.New("Saved certificate has no Wendy identity. Sign in again")
	}
	anchors, err := registrycrypto.SessionCAs(saved.Certificate.PemCertificateChain)
	return me, anchors, err
}

type lteIntentParams struct {
	Device        string
	IntentID      string
	Revision      int32
	ReaderKeyIDs  []string
	FactorySecret *cloudpbv2.SecretRef
	SecretWrite   *cloudpbv2.DeviceSecretWriteGrant
	ReplaceModem  bool
	ValidUntil    int64
}

// sessionOp runs registry-recipients, registry-approve and lte-intent.
func sessionOp(method string, saved savedRecord, keyID string, response, recipients []byte, keptRoots map[string]string, in lteIntentParams) (any, error) {
	me, anchors, err := sessionTrust(saved)
	if err != nil {
		return nil, err
	}
	tenant := saved.Profile.Tenant
	if method == "lte-intent" {
		response = recipients
	}
	var resp cloudpbv2.GetRecipientKeysResponse
	if err := proto.Unmarshal(response, &resp); err != nil {
		return nil, errors.New("Invalid recipient keys response")
	}
	switch method {
	case "registry-approve":
		priv, err := browserRegistryKey(saved.Profile, false, false)
		if err != nil {
			return nil, err
		}
		approval, err := browserApprovalKey(saved.Profile, false, false)
		if err != nil {
			return nil, err
		}
		payload, err := registrycrypto.ApproveSession(&resp, anchors, tenant, me, registrycrypto.KeyID(priv.PublicKey().Bytes()), keyID, approval)
		return map[string]any{"payload": payload}, err
	case "lte-intent":
		payload, readers, err := registrycrypto.BuildLTEIntent(&resp, anchors, tenant, registrycrypto.LTEIntent{
			Device: in.Device, IntentID: in.IntentID, Revision: in.Revision, ReaderKeyIDs: in.ReaderKeyIDs,
			FactorySecret: in.FactorySecret, SecretWrite: in.SecretWrite, ReplaceModem: in.ReplaceModem, ValidUntil: time.Unix(in.ValidUntil, 0),
		})
		if err != nil {
			return nil, err
		}
		list := []map[string]any{}
		for _, r := range readers {
			list = append(list, map[string]any{"principal": r.Principal, "keyId": r.KeyID, "machineName": r.MachineName})
		}
		id, _ := certs.ParseDevicePrincipal(in.Device) // BuildLTEIntent checked it
		return map[string]any{"payload": payload, "readers": list, "resource": registrycrypto.LTEResource(tenant, id.EntityID, in.IntentID)}, nil
	}
	// registry-recipients
	keys, conflicted := registrycrypto.VerifyRecipients(&resp, anchors, tenant)
	var self any
	mine := ""
	if priv, err := browserRegistryKey(saved.Profile, false, false); err == nil {
		mine = registrycrypto.KeyID(priv.PublicKey().Bytes())
		self = map[string]any{"keyId": mine, "status": "unregistered"}
	}
	list := []map[string]any{}
	for _, k := range keys {
		kind := "user"
		if k.Device {
			kind = "device"
		}
		status := k.Status(conflicted)
		if k.KeyID == mine && k.Principal == me {
			self = map[string]any{"keyId": mine, "status": status}
		}
		kept := keptRoots[k.Principal]
		list = append(list, map[string]any{
			"principal": k.Principal, "keyId": k.KeyID, "kind": kind, "status": status, "machineName": k.MachineName,
			"registeredAt": k.RegisteredAt.Format(time.RFC3339), "rootKeyId": k.RootKeyID,
			"rootChanged": kept != "" && k.RootKeyID != "" && kept != k.RootKeyID,
		})
	}
	return map[string]any{"self": self, "keys": list}, nil
}

func browserLTEStatus(saved savedRecord, device string, response []byte) (any, error) {
	_, anchors, err := sessionTrust(saved)
	if err != nil {
		return nil, err
	}
	var resp cloudpbv2.GetLteModemResponse
	if err := proto.Unmarshal(response, &resp); err != nil {
		return nil, errors.New("Invalid LTE modem response")
	}
	var out *registrycrypto.LTEStatus
	err = withBrowserLTEKept(saved, device, func(kept map[string]registrycrypto.LTEKept) error {
		out, err = registrycrypto.ReadLTEStatus(&resp, anchors, device, saved.Profile.Tenant, kept)
		return err
	})
	return out, err
}

func withBrowserLTEKept(saved savedRecord, device string, read func(map[string]registrycrypto.LTEKept) error) error {
	aad := "operator-key:" + saved.Profile.Tenant + ":" + saved.Profile.Subject
	kept := map[string]registrycrypto.LTEKept{}
	old, err := storageCall("loadLteKept", aad, device)
	if err != nil {
		return err
	}
	if old.Type() == js.TypeString && old.String() != "" {
		if err := json.Unmarshal([]byte(old.String()), &kept); err != nil || kept == nil {
			return errors.New("Saved LTE report state is invalid")
		}
	}
	if err := read(kept); err != nil {
		return err
	}
	if len(kept) == 0 {
		return nil
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	if old.Type() == js.TypeString && old.String() == string(raw) {
		return nil
	}
	_, err = storageCall("saveLteKept", aad, device, string(raw))
	return err
}

func browserLTERecovery(saved savedRecord, key hpke.PrivateKey, audience, device string, response, wrapsResponse []byte) (any, error) {
	me, anchors, err := sessionTrust(saved)
	if err != nil {
		return nil, err
	}
	var resp cloudpbv2.GetLteModemResponse
	if err := proto.Unmarshal(response, &resp); err != nil {
		return nil, errors.New("Invalid LTE modem response")
	}
	s := registrycrypto.SecretSession{OrganizationID: saved.Profile.Tenant, Principal: me, Audience: audience, Anchors: anchors, Key: key}
	lookup, err := s.LTERecoveryLookup(&resp, device)
	if err != nil {
		return nil, err
	}
	if wrapsResponse == nil {
		payload, err := proto.Marshal(lookup)
		return map[string]any{"wrapsRequest": payload}, err
	}
	var wraps cloudpbv2.GetMyWrapsResponse
	if err := proto.Unmarshal(wrapsResponse, &wraps); err != nil {
		return nil, errors.New("Invalid wraps response")
	}
	var recovered *registrycrypto.LTERecovery
	if err := withBrowserLTEKept(saved, device, func(kept map[string]registrycrypto.LTEKept) error {
		recovered, err = s.RecoverLTE(&resp, &wraps, device, kept)
		return err
	}); err != nil {
		if recovered != nil {
			clear(recovered.Password)
		}
		return nil, err
	}
	defer clear(recovered.Password)
	out := map[string]any{"password": string(recovered.Password), "previousModem": recovered.PreviousModem, "earlierBinding": recovered.EarlierBinding}
	if recovered.ObservedAt != "" {
		out["observedAt"] = recovered.ObservedAt
	}
	return out, nil
}

type secretParams struct {
	AppID   string `json:"appId"`
	Name    string `json:"name"`
	Version int32  `json:"version"`
	Value   []byte `json:"value"`
}

// secretOp runs secret-set, secret-verify and secret-grant. The secret key stays in the
// worker, and no value is ever returned.
func secretOp(method string, saved savedRecord, priv hpke.PrivateKey, audience string, response, recipients []byte, readerKeyIDs []string, in secretParams) (any, error) {
	defer clear(in.Value)
	me, anchors, err := sessionTrust(saved)
	if err != nil {
		return nil, err
	}
	session := registrycrypto.SecretSession{OrganizationID: saved.Profile.Tenant, Principal: me, Audience: audience, Anchors: anchors, Key: priv}
	ref := registrycrypto.SecretRef{AppID: in.AppID, Name: in.Name, Version: in.Version}
	readerList := func(readers []registrycrypto.Recipient) []map[string]any {
		list := []map[string]any{}
		for _, r := range readers {
			list = append(list, map[string]any{"principal": r.Principal, "keyId": r.KeyID, "machineName": r.MachineName})
		}
		return list
	}
	var held cloudpbv2.GetMyWrapsResponse
	if err := proto.Unmarshal(response, &held); err != nil {
		return nil, errors.New("Invalid wraps response")
	}
	verified := func(v *registrycrypto.VerifiedSecret) map[string]any {
		return map[string]any{"secretKeyId": v.KeyID, "setBy": v.SetBy, "signedAt": v.SignedAt.UTC().Format(time.RFC3339)}
	}
	if method == "secret-verify" {
		v, err := session.Verify(&held, ref)
		if err != nil {
			return nil, err
		}
		return verified(v), nil
	}
	var keys cloudpbv2.GetRecipientKeysResponse
	if err := proto.Unmarshal(recipients, &keys); err != nil {
		return nil, errors.New("Invalid recipient keys response")
	}
	wrapsResource := "org/" + session.OrganizationID + "/wraps"
	if method == "secret-grant" {
		grant, err := session.Grant(&held, &keys, ref, readerKeyIDs)
		if err != nil {
			return nil, err
		}
		wraps, err := proto.MarshalOptions{Deterministic: true}.Marshal(grant.Wraps)
		if err != nil {
			return nil, err
		}
		out := verified(grant.Secret)
		out["wrapsPayload"], out["wrapsResource"], out["readers"] = wraps, wrapsResource, readerList(grant.Readers)
		return out, nil
	}
	created, err := session.Create(&keys, ref, in.Value, readerKeyIDs)
	if err != nil {
		return nil, err
	}
	set, err := proto.MarshalOptions{Deterministic: true}.Marshal(created.Set)
	if err != nil {
		return nil, err
	}
	wraps, err := proto.MarshalOptions{Deterministic: true}.Marshal(created.Wraps)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"payload": set, "resource": registrycrypto.SecretResource(session.OrganizationID, in.AppID),
		"wrapsPayload": wraps, "wrapsResource": wrapsResource,
		"secretKeyId": created.KeyID, "readers": readerList(created.Readers),
	}, nil
}
