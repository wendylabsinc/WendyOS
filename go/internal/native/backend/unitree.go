package backend

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/robot"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// UnitreeRobot deliberately excludes robot keys and account credentials.
type UnitreeRobot struct {
	Serial, Name, Address string
	Paired, Connected     bool
}
type UnitreeSnapshot struct {
	Robots  []UnitreeRobot
	Warning string
}

func (b *Backend) UnitreePairings(session uint64) (UnitreeSnapshot, error) {
	if session == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		devices, err := unitree.Discover(ctx)
		result := UnitreeSnapshot{}
		for _, d := range devices {
			result.Robots = append(result.Robots, UnitreeRobot{Serial: d.Serial, Name: d.Name, Address: d.Address})
		}
		return result, err
	}
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return UnitreeSnapshot{}, err
	}
	listed, err := conn.UnitreeService.ListUnitreePairings(ctx, &pb.ListUnitreePairingsRequest{})
	if err != nil {
		return UnitreeSnapshot{}, err
	}
	byID := map[string]UnitreeRobot{}
	var serials []string
	for _, d := range listed.GetRobots() {
		if d == nil {
			continue
		}
		byID[d.Serial] = UnitreeRobot{d.Serial, d.Name, d.Address, d.Paired, d.Connected}
		serials = append(serials, d.Serial)
	}
	found, scanErr := conn.UnitreeService.DiscoverUnitreeRobots(ctx, &pb.DiscoverUnitreeRobotsRequest{KnownSerials: serials})
	for _, d := range found.GetRobots() {
		if d == nil {
			continue
		}
		old, ok := byID[d.Serial]
		if !ok {
			old = UnitreeRobot{Serial: d.Serial, Name: d.Name}
		}
		old.Address = d.Address
		byID[d.Serial] = old
	}
	result := UnitreeSnapshot{}
	if scanErr != nil {
		result.Warning = "LAN discovery failed. Saved pairings are shown; you can also enter a robot's IP address."
	}
	for _, d := range byID {
		result.Robots = append(result.Robots, d)
	}
	sort.Slice(result.Robots, func(i, j int) bool { return result.Robots[i].Serial < result.Robots[j].Serial })
	return result, nil
}

func (b *Backend) PairUnitree(session uint64, serial, name, address, region, email, password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return b.PairUnitreeContext(ctx, session, serial, name, address, region, email, password)
}

func (b *Backend) PairUnitreeContext(ctx context.Context, session uint64, serial, name, address, region, email, password string) error {
	if session == 0 {
		return errors.New("select a Wendy device before pairing")
	}
	if err := robot.ValidateTarget(serial, address); err != nil {
		return err
	}
	// Other desktop operations can hold the connection lock. Keep waiting for
	// that lock cancellable as well as the login and pairing requests.
	if err := b.lockUnitreeContext(ctx); err != nil {
		return err
	}
	defer b.mu.Unlock()
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	if !conn.IsMTLS && !conn.IsSessionProxy && !strings.HasPrefix(conn.Host, "unix:") {
		return errors.New("Unitree pairing requires an authenticated Wendy device connection")
	}
	return robot.Pair(ctx, conn.UnitreeService, serial, name, address, region, email, password)
}

func (b *Backend) lockUnitreeContext(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if b.mu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func (b *Backend) ForgetUnitree(session uint64, serial string) error {
	if session == 0 {
		return errors.New("select a Wendy device before forgetting a pairing")
	}
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	_, err = conn.UnitreeService.ForgetUnitree(ctx, &pb.ForgetUnitreeRequest{Serial: serial})
	return err
}

type UnitreeController = robot.UnitreeController
