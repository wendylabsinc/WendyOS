package cloudrelay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
)

const stunCookie = 0x2112a442

// This profile uses a fixed RFC 8489 attribute order and full SHA-256 integrity.
func directSTUNHeader(pkt []byte, kind, bodyLen uint16) {
	binary.BigEndian.PutUint16(pkt[0:2], kind)
	binary.BigEndian.PutUint16(pkt[2:4], bodyLen)
	binary.BigEndian.PutUint32(pkt[4:8], stunCookie)
	_, _ = rand.Read(pkt[8:20])
}

func directSTUNMAC(password, message []byte) []byte {
	mac := hmac.New(sha256.New, password)
	mac.Write(message)
	return mac.Sum(nil)
}

func startSTUNProbe(ctx context.Context, socket *net.UDPConn, server netip.AddrPort, start *pb.DirectSetupStart) (func(), error) {
	if len(start.StunUsername) != 16 || len(start.StunPassword) != 32 {
		return nil, fmt.Errorf("invalid Cloud STUN credentials")
	}
	var request [84]byte
	directSTUNHeader(request[:], 0x0001, 64)
	binary.BigEndian.PutUint16(request[20:22], 0x0006)
	binary.BigEndian.PutUint16(request[22:24], 22)
	b64.Encode(request[24:46], start.StunUsername)
	binary.BigEndian.PutUint16(request[48:50], 0x001c)
	binary.BigEndian.PutUint16(request[50:52], 32)
	copy(request[52:], directSTUNMAC(start.StunPassword, request[:48]))
	began := time.Now()
	if _, err := socket.WriteToUDPAddrPort(request[:], server); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var response [81]byte
		for i, next := range [...]time.Duration{100, 300, 700, 1000} {
			_ = socket.SetReadDeadline(began.Add(next * time.Millisecond))
			if ctx.Err() != nil {
				return
			}
			if i != 0 {
				if _, err := socket.WriteToUDPAddrPort(request[:], server); err != nil {
					return
				}
			}
			for ctx.Err() == nil {
				n, source, err := socket.ReadFromUDPAddrPort(response[:])
				if err != nil {
					break
				}
				if source == server && validSTUNReply(response[:n], request[8:20], start.StunPassword, server.Addr().Is6()) {
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		_ = socket.SetReadDeadline(time.Now())
		<-done
		_ = socket.SetReadDeadline(time.Time{})
	}, nil
}

func validSTUNReply(reply, transaction, password []byte, ipv6 bool) bool {
	addrLen, family := 8, byte(1)
	if ipv6 {
		addrLen, family = 20, 2
	}
	integrity := 24 + addrLen
	return len(reply) == integrity+36 &&
		binary.BigEndian.Uint16(reply[:2]) == 0x0101 &&
		int(binary.BigEndian.Uint16(reply[2:4])) == len(reply)-20 &&
		binary.BigEndian.Uint32(reply[4:8]) == stunCookie &&
		bytes.Equal(reply[8:20], transaction) &&
		binary.BigEndian.Uint16(reply[20:22]) == 0x0020 &&
		int(binary.BigEndian.Uint16(reply[22:24])) == addrLen &&
		reply[24] == 0 && reply[25] == family &&
		binary.BigEndian.Uint16(reply[26:28]) != stunCookie>>16 &&
		binary.BigEndian.Uint16(reply[integrity:integrity+2]) == 0x001c &&
		binary.BigEndian.Uint16(reply[integrity+2:integrity+4]) == 32 &&
		hmac.Equal(reply[integrity+4:], directSTUNMAC(password, reply[:integrity]))
}

func sendPunch(socket *net.UDPConn, peer netip.AddrPort) error {
	var packet [20]byte
	directSTUNHeader(packet[:], 0x0011, 0)
	_, err := socket.WriteToUDPAddrPort(packet[:], peer)
	return err
}

func repeatPunch(ctx context.Context, socket *net.UDPConn, peer netip.AddrPort) {
	for _, wait := range [...]time.Duration{100, 200, 400} {
		timer := time.NewTimer(wait * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			_ = sendPunch(socket, peer)
		}
	}
}
