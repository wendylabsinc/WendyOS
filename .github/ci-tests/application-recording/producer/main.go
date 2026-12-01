// Build this client in the private app context with the product's generated bindings.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

func main() {
	if len(os.Args) == 1 {
		for {
			time.Sleep(time.Hour)
		} // Keep the deployed app available for operator attach.
	}
	if err := produce(); err != nil {
		log.Fatal(err)
	}
}

func produce() error {
	if len(os.Args) != 3 || (os.Args[1] != "first" && os.Args[1] != "newest") {
		return fmt.Errorf("expected first|newest and an owned record ID")
	}
	dir := os.Getenv("WENDY_DATA_STREAM_DIR")
	if dir == "" {
		return fmt.Errorf("missing injected stream directory")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return err
	}
	// Three synthetic readings, with the same units and timing as send_durable.py.
	timing := &pb.SampleTiming{Clock: "CLOCK_BOOTTIME", BootId: strings.TrimSpace(string(boot)), Count: 3,
		StartNanos: proto.Int64(now.Nano() - 2_000_000), PeriodNanos: proto.Int64(1_000_000)}
	values := &pb.Float64Values{Values: []float64{21.5, 21.6, 21.4}}
	batch := &pb.TimeSeriesBatch{Timing: timing, Columns: []*pb.SampleColumn{{Values: &pb.SampleColumn_Float64Values{Float64Values: values}}}}
	record := &pb.Record{Id: os.Args[2], Timing: timing, BootId: timing.BootId, ClientBoottimeNanos: timing.StartNanos}
	encode := func() ([]byte, error) {
		record.Payload, err = proto.Marshal(batch)
		if err != nil {
			return nil, err
		}
		return proto.Marshal(record)
	}
	original, err := encode()
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unixpacket", filepath.Join(dir, "samples.sock"), 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	var acks []string
	send := func(packet []byte, want pb.Ack_State) error {
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		n, err := conn.Write(packet)
		if err != nil {
			return err
		}
		if n != len(packet) {
			return fmt.Errorf("short packet %d", n)
		}
		var response [4096]byte
		n, err = conn.Read(response[:])
		if err != nil {
			return err
		}
		var ack pb.Ack
		if err := proto.Unmarshal(response[:n], &ack); err != nil {
			return err
		}
		if ack.Id != record.Id || ack.State != want || (ack.Error != "") != (want == pb.Ack_REJECTED) {
			return fmt.Errorf("unexpected ack for %s: %v", record.Id, &ack)
		}
		if want == pb.Ack_REJECTED && !strings.Contains(ack.Error, "ID already used with different content") {
			return fmt.Errorf("expected conflicting ID rejection: %s", ack.Error)
		}
		acks = append(acks, ack.State.String())
		return nil
	}
	if err := send(original, pb.Ack_COMMITTED); err != nil {
		return err
	}
	if os.Args[1] == "first" {
		if err := send(original, pb.Ack_DUPLICATE); err != nil {
			return err
		}
		values.Values[0] = 99 // Still a valid typed batch. Only the retained ID conflicts.
		changed, err := encode()
		if err != nil {
			return err
		}
		if err := send(changed, pb.Ack_REJECTED); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"app": os.Getenv("WENDY_APP_ID"), "id": record.Id, "acks": acks, "envelope": original})
}
