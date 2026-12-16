package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

type pushTestConn struct {
	grpc.ClientConnInterface
	calls       int
	success     bool
	err         error
	enabled     bool
	topic       string
	environment pb.APNSEnvironment
}

func (c *pushTestConn) Invoke(ctx context.Context, method string, in, out any, _ ...grpc.CallOption) error {
	c.calls++
	if c.err != nil {
		return c.err
	}
	var token []byte
	var topic string
	var environment pb.APNSEnvironment
	if c.enabled {
		if method != pb.APNSService_RegisterDeviceToken_FullMethodName {
			return errors.New("wrong RPC")
		}
		r := in.(*pb.APNSRegisterDeviceTokenRequest)
		token = r.DeviceToken
		topic = r.Topic
		environment = r.Environment
		out.(*pb.APNSRegisterDeviceTokenResponse).Success = c.success
	} else {
		if method != pb.APNSService_UnregisterDeviceToken_FullMethodName {
			return errors.New("wrong RPC")
		}
		r := in.(*pb.APNSUnregisterDeviceTokenRequest)
		token = r.DeviceToken
		topic = r.Topic
		environment = r.Environment
		out.(*pb.APNSUnregisterDeviceTokenResponse).Success = c.success
	}
	if string(token) != "apple-token" || topic != c.topic || environment != c.environment {
		return errors.New("registration changed")
	}
	return nil
}
func TestDesktopPushRegistrationConfirmedByCloud(t *testing.T) {
	for _, topic := range []string{"dev.wendy.desktop", "dev.wendy.mobile", "dev.wendy.WendyCompanion", "dev.wendy.ccr"} {
		for _, environment := range []pb.APNSEnvironment{pb.APNSEnvironment_APNS_ENVIRONMENT_DEVELOPMENT, pb.APNSEnvironment_APNS_ENVIRONMENT_PRODUCTION} {
			for _, enabled := range []bool{true, false} {
				for _, success := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/%s/enabled=%t/success=%t", topic, environment, enabled, success), func(t *testing.T) {
						conn := &pushTestConn{enabled: enabled, success: success, topic: topic, environment: environment}
						err := setDesktopPushRegistration(context.Background(), conn, []byte("apple-token"), topic, int32(environment), enabled)
						if conn.calls != 1 || (err == nil) != success {
							t.Fatalf("calls=%d err=%v", conn.calls, err)
						}
					})
				}
			}
		}
	}
	conn := &pushTestConn{enabled: true, err: errors.New("cloud unavailable")}
	if err := setDesktopPushRegistration(context.Background(), conn, []byte("apple-token"), "dev.wendy.mobile", 1, true); err == nil {
		t.Fatal("ignored Cloud error")
	}
}
func TestDesktopPushRejectsInvalidAndCancelled(t *testing.T) {
	for _, item := range []struct {
		token []byte
		topic string
		env   int32
	}{
		{nil, "dev.wendy.mobile", 1}, {[]byte("token"), "another.app", 1}, {[]byte("token"), "dev.wendy.mobile", 0},
		{nil, "dev.wendy.ccr", 2}, {make([]byte, 4097), "dev.wendy.ccr", 2}, {[]byte("token"), "dev.wendy.ccr", 0},
		{[]byte("token"), "dev.wendy.ccr.beta", 2}, {[]byte("token"), "dev.wendy.ccr.evil", 2},
	} {
		conn := &pushTestConn{}
		if err := setDesktopPushRegistration(context.Background(), conn, item.token, item.topic, item.env, true); err == nil || conn.calls != 0 {
			t.Fatal("invalid registration reached Cloud")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn := &pushTestConn{}
	if err := setDesktopPushRegistration(ctx, conn, []byte("token"), "dev.wendy.mobile", 1, true); err == nil || conn.calls != 0 {
		t.Fatal("cancelled registration reached Cloud")
	}
}

type fcmTestConn struct {
	grpc.ClientConnInterface
	calls   int
	success bool
	err     error
	enabled bool
}

func (c *fcmTestConn) Invoke(ctx context.Context, method string, in, out any, _ ...grpc.CallOption) error {
	c.calls++
	if c.err != nil {
		return c.err
	}
	var installation, pkg string
	if c.enabled {
		if method != pb.FCMService_RegisterInstallation_FullMethodName {
			return errors.New("wrong RPC")
		}
		r := in.(*pb.FCMRegisterInstallationRequest)
		installation, pkg = r.InstallationId, r.PackageName
		out.(*pb.FCMRegisterInstallationResponse).Success = c.success
	} else {
		if method != pb.FCMService_UnregisterInstallation_FullMethodName {
			return errors.New("wrong RPC")
		}
		r := in.(*pb.FCMUnregisterInstallationRequest)
		installation, pkg = r.InstallationId, r.PackageName
		out.(*pb.FCMUnregisterInstallationResponse).Success = c.success
	}
	if installation != "fid-1" || pkg != "dev.wendy.ccr" {
		return errors.New("registration changed")
	}
	return nil
}

func TestDesktopFCMRegistrationConfirmedByCloud(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		for _, success := range []bool{true, false} {
			t.Run(fmt.Sprintf("enabled=%t/success=%t", enabled, success), func(t *testing.T) {
				conn := &fcmTestConn{enabled: enabled, success: success}
				err := setDesktopFCMRegistration(context.Background(), conn, "fid-1", "dev.wendy.ccr", enabled)
				if conn.calls != 1 || (err == nil) != success {
					t.Fatalf("calls=%d err=%v", conn.calls, err)
				}
			})
		}
	}
	conn := &fcmTestConn{enabled: true, err: errors.New("cloud unavailable")}
	if err := setDesktopFCMRegistration(context.Background(), conn, "fid-1", "dev.wendy.ccr", true); err == nil {
		t.Fatal("ignored Cloud error")
	}
}

func TestDesktopFCMRejectsInvalidAndCancelled(t *testing.T) {
	for _, item := range []struct{ installation, pkg string }{
		{"", "dev.wendy.ccr"}, {"fid 1", "dev.wendy.ccr"}, {"fid-1\n", "dev.wendy.ccr"}, {"fid\u00a01", "dev.wendy.ccr"},
		{"fid-\u00e9", "dev.wendy.ccr"}, {"fid-1\x00", "dev.wendy.ccr"}, {"fid-1\x7f", "dev.wendy.ccr"}, {"fid-\xff", "dev.wendy.ccr"},
		{"fid-1:APA91b", "dev.wendy.ccr"}, {"fid/1", "dev.wendy.ccr"},
		{strings.Repeat("a", 257), "dev.wendy.ccr"},
		{"fid-1", ""},
	} {
		for _, enabled := range []bool{true, false} {
			conn := &fcmTestConn{enabled: enabled}
			if err := setDesktopFCMRegistration(context.Background(), conn, item.installation, item.pkg, enabled); err == nil || conn.calls != 0 {
				t.Fatalf("invalid registration reached Cloud: %q %q", item.installation, item.pkg)
			}
		}
	}
	// The longest id Cloud stores is accepted.
	long := &fcmLengthConn{}
	if err := setDesktopFCMRegistration(context.Background(), long, strings.Repeat("a", 256), "dev.wendy.ccr", true); err != nil || long.calls != 1 {
		t.Fatalf("a 256-byte id was refused: calls=%d err=%v", long.calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn := &fcmTestConn{enabled: true}
	if err := setDesktopFCMRegistration(ctx, conn, "fid-1", "dev.wendy.ccr", true); err == nil || conn.calls != 0 {
		t.Fatal("cancelled registration reached Cloud")
	}
	// An account that is not signed in never reaches Cloud either.
	if err := DesktopFCMRegistration(context.Background(), "", "", "dev.wendy.ccr", true); err == nil {
		t.Fatal("an empty installation ID was accepted")
	}
}

type fcmLengthConn struct {
	grpc.ClientConnInterface
	calls int
}

func (c *fcmLengthConn) Invoke(_ context.Context, _ string, _, out any, _ ...grpc.CallOption) error {
	c.calls++
	out.(*pb.FCMRegisterInstallationResponse).Success = true
	return nil
}
