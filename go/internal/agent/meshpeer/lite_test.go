package meshpeer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	roles "github.com/wendylabsinc/wendy/go/proto/gen/meshrolespb/v1"
)

func serveTest(t *testing.T, s LiteServer, method uint16) net.Conn {
	t.Helper()
	peer, err := meshid.DeviceFromPrincipal("spiffe://wendy.sh/tenant/614eac64-0274-481e-a230-afdca0ac629b/device/2b1c0000-0000-4000-8000-000000000445")
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	done := make(chan struct{})
	go func() { defer close(done); defer b.Close(); s.Serve(t.Context(), peer, method, b) }()
	t.Cleanup(func() {
		a.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("server did not exit")
		}
	})
	return a
}

func TestLiteConfirm(t *testing.T) {
	s := LiteServer{Confirm: func(ctx context.Context, peer meshid.Device, req *roles.ConfirmRoleRequest) (*roles.ConfirmRoleResponse, error) {
		return &roles.ConfirmRoleResponse{Ready: req.Role == "a" && req.Run == 9}, nil
	}}
	for _, test := range []struct {
		name       string
		req, reply []byte
	}{
		{"held", []byte{0, 5, 10, 1, 'a', 16, 9}, []byte{0, 2, 8, 1}},
		{"previous run", []byte{0, 5, 10, 1, 'a', 16, 8}, []byte{0, 0}},
		{"no run", []byte{0, 3, 10, 1, 'a'}, nil},
		{"invalid role", []byte{0, 5, 10, 1, ' ', 16, 9}, nil},
		{"malformed", []byte{0, 1, 10}, nil},
		{"over budget", []byte{0, 129}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := serveTest(t, s, confirmRole)
			if _, err := c.Write(test.req); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(got, test.reply) {
				t.Fatalf("reply %x: %v", got, err)
			}
		})
	}
}
func TestLiteTruncatedConfirmation(t *testing.T) {
	var resp roles.ConfirmRoleResponse
	if err := readProto(bytes.NewReader([]byte{0, 2, 8}), &resp, 128); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated response: %v", err)
	}
}
