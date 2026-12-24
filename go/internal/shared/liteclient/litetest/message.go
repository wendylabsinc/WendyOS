// Package litetest exchanges framed WendyCom messages with test devices.
package litetest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

// Read receives one framed message.
func Read(conn net.Conn) (*pb.WendyComMessage, error) {
	var header [8]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return nil, err
	}
	if header[0] != 0xa5 || header[1] != 2 {
		return nil, fmt.Errorf("unexpected WendyCom header: %x", header)
	}
	body := make([]byte, binary.BigEndian.Uint16(header[6:]))
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	message := new(pb.WendyComMessage)
	return message, proto.Unmarshal(body, message)
}

// Write sends one framed message.
func Write(conn net.Conn, message *pb.WendyComMessage) error {
	body, err := proto.Marshal(message)
	if err != nil {
		return err
	}
	header := []byte{0xa5, 2, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(header[6:], uint16(len(body)))
	_, err = conn.Write(append(header, body...))
	return err
}
