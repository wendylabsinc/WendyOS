package camera

import (
	"context"
	"errors"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"github.com/wendylabsinc/wendy/go/sensorlink"
)

type trackingLiteClient struct {
	LiteClient
	done         chan struct{}
	active       map[uint32]bool
	listener     func(*pb.SensorData)
	subscribeErr error
	calls        int
}

func (c *trackingLiteClient) Done() <-chan struct{} { return c.done }

func (c *trackingLiteClient) AddSensorDataListener(fn func(*pb.SensorData)) func() {
	c.calls++
	c.listener = fn
	return func() { c.listener = nil }
}

func (c *trackingLiteClient) SensorLinkSubscribe(ids []uint32, _ time.Duration) error {
	c.calls++
	c.active[ids[0]] = true
	return c.subscribeErr
}

func (c *trackingLiteClient) SensorLinkUnsubscribe(ids []uint32, _ time.Duration) error {
	c.calls++
	delete(c.active, ids[0])
	return nil
}

func TestLiteExclusiveSubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c := &trackingLiteClient{done: make(chan struct{}), active: make(map[uint32]bool)}
	ch := &pb.SensorDescriptor{ChannelId: 7, Format: &pb.SensorDescriptor_Video{Video: &pb.VideoFormat{Codec: pb.VideoFormat_MJPEG}}}
	first, err := OpenLite(ctx, c, ch)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	c.subscribeErr = errors.New("ack failed")
	if _, err := OpenLite(ctx, c, ch); err == nil || c.calls != 2 || !c.active[7] || c.listener == nil {
		t.Fatalf("duplicate open disturbed subscription: %v, calls %d", err, c.calls)
	}
	c.listener(&pb.SensorData{ChannelId: 7, FrameSeq: 4, Flags: sensorlink.FlagLastChunk})
	if f, err := first.Recv(); err != nil || f.Seq != 4 {
		t.Fatalf("surviving stream: %v, %v", f, err)
	}
	first.Close()
	if _, err := OpenLite(ctx, c, ch); !errors.Is(err, c.subscribeErr) || c.active[7] || c.listener != nil {
		t.Fatalf("failed subscribe cleanup: %v", err)
	}
	c.subscribeErr = nil
	next, err := OpenLite(ctx, c, ch)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}
