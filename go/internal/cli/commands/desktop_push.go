package commands

import (
	"context"
	"errors"
	"strings"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// DesktopPushRegistration binds this installation's APNs token to the explicitly
// selected signed-in human account. Cloud derives the recipient from authentication.
func DesktopPushRegistration(ctx context.Context, account string, token []byte, topic string, environment int32, enabled bool) error {
	if err := validateDesktopPush(token, topic, environment); err != nil {
		return err
	}
	auth, err := desktopCloudAuth(account, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return withCloud(ctx, auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		return setDesktopPushRegistration(ctx, conn, token, topic, environment, enabled)
	})
}

func validateDesktopPush(token []byte, topic string, environment int32) error {
	if len(token) == 0 || len(token) > 4096 {
		return errors.New("Apple did not provide a valid push token")
	}
	if topic != "dev.wendy.desktop" && topic != "dev.wendy.mobile" && topic != "dev.wendy.WendyCompanion" && topic != "dev.wendy.ccr" {
		return errors.New("unsupported Wendy application")
	}
	if environment != 1 && environment != 2 {
		return errors.New("this build is not provisioned for Apple push notifications")
	}
	return nil
}

func setDesktopPushRegistration(ctx context.Context, conn grpc.ClientConnInterface, token []byte, topic string, environment int32, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateDesktopPush(token, topic, environment); err != nil {
		return err
	}
	client := pb.NewAPNSServiceClient(conn)
	if enabled {
		response, err := client.RegisterDeviceToken(ctx, &pb.APNSRegisterDeviceTokenRequest{DeviceToken: token, Topic: topic, Environment: pb.APNSEnvironment(environment)})
		if err != nil {
			return err
		}
		if !response.GetSuccess() {
			return errors.New("Wendy Cloud did not confirm notification registration")
		}
	} else {
		response, err := client.UnregisterDeviceToken(ctx, &pb.APNSUnregisterDeviceTokenRequest{DeviceToken: token, Topic: topic, Environment: pb.APNSEnvironment(environment)})
		if err != nil {
			return err
		}
		if !response.GetSuccess() {
			return errors.New("Wendy Cloud did not confirm notification removal")
		}
	}
	return nil
}

// DesktopFCMRegistration binds this Android installation, named by its Firebase
// installation ID, to the explicitly selected signed-in human account. Cloud
// derives the recipient from authentication.
func DesktopFCMRegistration(ctx context.Context, account, installationID, packageName string, enabled bool) error {
	if err := validateDesktopFCM(installationID, packageName); err != nil {
		return err
	}
	auth, err := desktopCloudAuth(account, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return withCloud(ctx, auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		return setDesktopFCMRegistration(ctx, conn, installationID, packageName, enabled)
	})
}

// The limits Cloud applies, checked here so a bad value never leaves the phone: at most 256
// bytes of URL-safe base64, which is what Firebase makes an installation ID from. A legacy
// registration token, which an old Google Play services hands out instead, has a colon.
func validateDesktopFCM(installationID, packageName string) error {
	urlSafe := func(r rune) bool {
		return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_'
	}
	if installationID == "" || len(installationID) > 256 || strings.ContainsFunc(installationID, func(r rune) bool { return !urlSafe(r) }) {
		return errors.New("Firebase did not provide a valid installation ID")
	}
	// Which applications may register is Cloud's list alone.
	if packageName == "" {
		return errors.New("unsupported Wendy application")
	}
	return nil
}

func setDesktopFCMRegistration(ctx context.Context, conn grpc.ClientConnInterface, installationID, packageName string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateDesktopFCM(installationID, packageName); err != nil {
		return err
	}
	client := pb.NewFCMServiceClient(conn)
	if enabled {
		response, err := client.RegisterInstallation(ctx, &pb.FCMRegisterInstallationRequest{InstallationId: installationID, PackageName: packageName})
		if err != nil {
			return err
		}
		if !response.GetSuccess() {
			return errors.New("Wendy Cloud did not confirm notification registration")
		}
		return nil
	}
	response, err := client.UnregisterInstallation(ctx, &pb.FCMUnregisterInstallationRequest{InstallationId: installationID, PackageName: packageName})
	if err != nil {
		return err
	}
	if !response.GetSuccess() {
		return errors.New("Wendy Cloud did not confirm notification removal")
	}
	return nil
}
