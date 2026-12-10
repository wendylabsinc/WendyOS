package twinrobot

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/twinaction"
)

func TestRemotePreservesActionRecovery(t *testing.T) {
	for _, tt := range []struct {
		code string
		want failure.Info
	}{
		{"permission_denied", failure.Info{Code: failure.AccessDenied}},
		{"unauthenticated", failure.Info{Code: failure.AuthenticationRequired, Remedy: failure.SignIn}},
		{"robot_busy", failure.Info{Code: failure.ServiceBusy, Remedy: failure.Wait}},
		{"unavailable", failure.Info{Code: failure.ServiceBusy, Remedy: failure.Retry}},
		{"", failure.Info{}},
	} {
		t.Run(tt.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(twinaction.ErrorCodeHeader, tt.code)
				http.Error(w, "The connection is unavailable.", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			remote := Remote{Client: server.Client(), URL: server.URL + "/"}
			_, err := remote.Call(Request{Operation: "poll"})
			if err == nil {
				t.Fatal("accepted a failed action")
			}
			if got := failure.Describe(err); got != tt.want {
				t.Fatalf("recovery = %+v, want %+v", got, tt.want)
			}
		})
	}
}
