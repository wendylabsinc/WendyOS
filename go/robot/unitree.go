// Package robot manages Unitree sessions and motion leases independently of a UI.
package robot

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitreecloud"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/status"
)

// Login is scoped to one requested pairing. Secrets never cross the C bridge
// on the way back, and direct Mac connections keep no credentials on disk.
func unitreeKey(ctx context.Context, serial, region, email, password string) (string, bool, error) {
	if email == "" && password == "" {
		return "", false, nil
	}
	client, err := unitreecloud.NewClient(region)
	if err != nil {
		return "", false, err
	}
	account, err := client.Login(ctx, email, password)
	if err != nil {
		return "", false, errors.New(unitreecloud.LoginFailureMessage(err))
	}
	for _, d := range account.Devices {
		if d.Serial == serial {
			return d.EncryptionKey, true, nil
		}
	}
	return "", false, errors.New("this robot is not bound to the Unitree account; bind it in the Unitree Go app first")
}

func ValidateTarget(serial, address string) error {
	ip := net.ParseIP(address)
	if !unitree.ValidSerial(serial) || ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || (!ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast()) {
		return errors.New("enter the robot's serial number and unicast IPv4 address")
	}
	return nil
}

// PairRequest constructs an agent request without forwarding vendor tokens.
func PairRequest(serial, name, address, key string, account bool) *pb.PairUnitreeRequest {
	req := &pb.PairUnitreeRequest{Serial: serial, Name: name, Address: address, EncryptionKey: key}
	if account && key == "" {
		req.Token = unitree.AccountFlowMarker
	}
	return req
}

// Pair uses an authenticated device service. Credentials are used only for
// this operation. The caller must verify the transport before calling Pair.
func Pair(ctx context.Context, service pb.WendyUnitreeServiceClient, serial, name, address, region, email, password string) error {
	if err := ValidateTarget(serial, address); err != nil {
		return err
	}
	key, account, err := unitreeKey(ctx, serial, region, email, password)
	if err != nil {
		return err
	}
	req := PairRequest(serial, name, address, key, account)
	response, err := service.PairUnitree(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("Go2 pairing timed out or was canceled. Check the Wendy device connection and retry.")
		}
		return errors.New(unitree.SafeConnectionFailureMessage(status.Convert(err).Message()))
	}
	if response.GetRobot() == nil || !response.GetRobot().GetPaired() {
		return errors.New("the Wendy device did not confirm the Unitree pairing")
	}
	return nil
}

type unitreeControlLink interface {
	Move(context.Context, float64, float64, float64) error
	Stop(context.Context) error
	Close() error
	Connected() bool
}

// A separate controller keeps discovery, login, and agent RPCs off the motion
// path. Handles prevent a disappearing view from stopping a newer connection.
type UnitreeController struct {
	closed             bool
	mu                 sync.Mutex
	link               unitreeControlLink
	handle, generation uint64
	timer              *time.Timer
	lease              time.Duration
	videoFrames        <-chan unitree.VideoFrame
	videoCancel        func()
}

func (c *UnitreeController) Connect(ctx context.Context, serial, address, region, email, password string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := ValidateTarget(serial, address); err != nil {
		return 0, err
	}
	key, signedIn, err := unitreeKey(ctx, serial, region, email, password)
	if err != nil {
		return 0, err
	}
	link, err := unitree.Connect(ctx, address, "", key)
	if err != nil {
		message := unitree.ConnectionFailureMessage(err)
		if signedIn {
			message = "Unitree sign-in succeeded. " + message
		}
		return 0, errors.New(message)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		_ = link.Close()
		return 0, err
	}
	if c.closed {
		_ = link.Close()
		return 0, errors.New("the app is shutting down")
	}
	c.closeLocked()
	c.handle++
	c.link = link
	return c.handle, nil
}
func (c *UnitreeController) cancelLeaseLocked() {
	c.generation++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}
func (c *UnitreeController) stopLocked() error {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	return c.link.Stop(ctx)
}
func (c *UnitreeController) closeLocked() {
	c.cancelLeaseLocked()
	c.stopVideoLocked()
	if c.link != nil {
		_ = c.stopLocked()
		_ = c.link.Close()
		c.link = nil
	}
}
func (c *UnitreeController) Close(handle uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if handle != c.handle || c.link == nil {
		return nil
	}
	c.cancelLeaseLocked()
	err := c.stopLocked()
	c.stopVideoLocked()
	_ = c.link.Close()
	c.link = nil
	return err
}
func (c *UnitreeController) Move(handle uint64, forward, lateral, yaw float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if handle == 0 || handle != c.handle || c.link == nil {
		return errors.New("connect to the Go2 before using remote control")
	}
	c.cancelLeaseLocked()
	if !unitree.ValidMotion(forward, lateral, yaw) {
		_ = c.stopLocked()
		return errors.New("Go2 velocity outside limits")
	}
	if forward == 0 && lateral == 0 && yaw == 0 {
		return c.stopLocked()
	}
	if !c.link.Connected() {
		_ = c.stopLocked()
		return errors.New("Go2 disconnected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	err := c.link.Move(ctx, forward, lateral, yaw)
	cancel()
	if err != nil {
		_ = c.stopLocked()
		return errors.New("Could not send movement to Go2; Stop was attempted. Check the robot connection.")
	}
	generation := c.generation
	lease := c.lease
	if lease == 0 {
		lease = 500 * time.Millisecond
	}
	c.timer = time.AfterFunc(lease, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.handle == handle && c.generation == generation && c.link != nil {
			_ = c.stopLocked()
		}
	})
	return nil
}

// Shutdown also rejects a connection whose dial finishes after app termination starts.
func (c *UnitreeController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.closeLocked()
}
