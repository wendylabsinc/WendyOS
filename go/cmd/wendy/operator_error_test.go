package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOperatorRecoveryJSONIsRetryableWithNextSteps(t *testing.T) {
	st, err := status.New(codes.Unavailable, "this computer has no authenticated connections to nearby routers").WithDetails(&errdetails.ErrorInfo{
		Domain: "wendy.sessionbroker", Reason: "OPERATOR_NO_PEERS",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = fmt.Errorf("getting agent version: %w", st.Err())
	class := errorClass(err)
	env := newErrorEnvelope(err, class, outcomeForClass(class), nil)
	if !env.Error.Retryable || env.Error.Exit != exitUnreachable || len(env.Error.NextSteps) == 0 {
		t.Fatalf("local reconnect should be actionable and retryable: %+v", env.Error)
	}
	if !strings.Contains(env.Error.Message, "no authenticated connections") || !strings.Contains(strings.Join(env.Error.NextSteps, " "), "automatically") {
		t.Fatalf("local router cause or automatic recovery missing: %+v", env.Error)
	}
	text := renderError(err)
	for _, step := range env.Error.NextSteps {
		if strings.Count(text, step) != 1 {
			t.Fatalf("human output must show recovery once: %q", text)
		}
	}
	for _, code := range []codes.Code{codes.PermissionDenied, codes.Unauthenticated} {
		err := status.Error(code, "peer rejected authentication")
		class := errorClass(err)
		env := newErrorEnvelope(err, class, outcomeForClass(class), nil)
		if env.Error.Retryable {
			t.Fatalf("authentication failure became retryable: %+v", env.Error)
		}
	}
}

func TestNetConnectStartupErrors(t *testing.T) {
	for _, tc := range []struct {
		err                       error
		code, explanation, action string
	}{
		{sessionbroker.ErrNoReadyCarrier, "no_ready_carrier", "start a network connection", "turn on Bluetooth"},
		{sessionbroker.ErrCarrierStartupTimeout, "readiness_timeout", "ran out of time", "Run 'wendy net connect' to try again"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			text := renderError(tc.err)
			if !strings.Contains(text, tc.explanation) || !strings.Contains(text, tc.action) || strings.Contains(text, tc.code) {
				t.Fatalf("unexpected terminal message: %q", text)
			}
			class := errorClass(tc.err)
			body := newErrorEnvelope(tc.err, class, outcomeForClass(class), nil).Error
			if body.Code != tc.code || body.Exit != exitNotReady || !body.Retryable || !strings.Contains(strings.Join(body.NextSteps, " "), tc.action) {
				t.Fatalf("unexpected JSON error: %+v", body)
			}
		})
	}
}

func TestNetConnectExplainsMalformedSettingsBeforeStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", dir)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	root := commands.NewRootCmd()
	root.SetArgs([]string{"net", "connect", "--json=false"})
	err := root.Execute()
	if err == nil {
		t.Fatal("connect succeeded with invalid settings")
	}
	if text := renderError(err); !strings.Contains(text, path) || !strings.Contains(text, "editing mistakes") || strings.Contains(text, "invalid character") {
		t.Fatalf("unexpected terminal message: %q", text)
	}
}
