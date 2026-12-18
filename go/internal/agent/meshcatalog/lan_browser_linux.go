//go:build linux

package meshcatalog

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"golang.org/x/sys/unix"
)

func (b *LANBrowser) Run(ctx context.Context) error {
	if b == nil || ctx == nil {
		return errors.New("missing LAN browser or context")
	}
	return b.run(ctx, func() ([]localmesh.PhysicalLANInterface, error) {
		return localmesh.ScanPhysicalLANInterfaces(b.ethernet, b.wifi)
	})
}

func (b *LANBrowser) run(ctx context.Context, scan func() ([]localmesh.PhysicalLANInterface, error)) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	updates, err := watchLANInterfaces(ctx)
	if err != nil {
		return fmt.Errorf("watch host DNS-SD interfaces: %w", err)
	}
	retries := make(chan struct{}, 1)
	type worker struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	workers := make(map[string]worker)
	defer func() {
		for _, item := range workers {
			item.cancel()
		}
		for _, item := range workers {
			<-item.done
		}
		b.mu.Lock()
		b.current = nil
		b.mu.Unlock()
	}()
	for {
		interfaces, err := scan()
		if err != nil {
			return err
		}
		wanted := make(map[string]localmesh.PhysicalLANInterface, len(interfaces))
		byLink := make(map[int][]localmesh.PhysicalLANInterface)
		for _, iface := range interfaces {
			byLink[iface.Index] = append(byLink[iface.Index], iface)
		}
		for _, addresses := range byLink {
			slices.SortFunc(addresses, func(a, b localmesh.PhysicalLANInterface) int {
				return strings.Compare(a.IP.String(), b.IP.String())
			})
			var signature strings.Builder
			for _, addr := range addresses {
				fmt.Fprintf(&signature, "/%s/%s", addr.IP, addr.Net)
			}
			for _, iface := range addresses {
				key := fmt.Sprintf("%d/%s/%s%s", iface.Index, iface.Name, iface.IP, signature.String())
				wanted[key] = iface
			}
		}
		for key, item := range workers {
			_, keep := wanted[key]
			if keep {
				select {
				case <-item.done:
					keep = false
				default:
				}
			}
			if !keep {
				item.cancel()
				<-item.done
				delete(workers, key)
			}
		}
		for key, iface := range wanted {
			if _, exists := workers[key]; exists {
				continue
			}
			workerCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			workers[key] = worker{cancel: cancel, done: done}
			go func() {
				_ = b.runInterface(workerCtx, iface, byLink[iface.Index]...)
				close(done)
				if workerCtx.Err() != nil {
					return
				}
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-workerCtx.Done():
				case <-timer.C:
					select {
					case retries <- struct{}{}:
					default:
					}
				}
			}()
		}
		b.mu.Lock()
		b.current = append([]localmesh.PhysicalLANInterface(nil), interfaces...)
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-retries:
		case err, ok := <-updates:
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return fmt.Errorf("watch host DNS-SD interfaces: %w", err)
			}
			if !ok {
				return errors.New("host DNS-SD interface watch closed")
			}
		}
	}
}

func lanSocketControl(name string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var inner error
		if err := raw.Control(func(fd uintptr) {
			inner = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			if inner == nil {
				inner = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			}
			if inner == nil {
				inner = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, name)
			}
		}); err != nil {
			return err
		}
		return inner
	}
}

func (b *LANBrowser) runInterface(ctx context.Context, iface localmesh.PhysicalLANInterface, addresses ...localmesh.PhysicalLANInterface) error {
	nic, err := net.InterfaceByIndex(iface.Index)
	if err != nil || nic.Name != iface.Name {
		return fmt.Errorf("LAN mDNS interface changed: %v", err)
	}
	multicast, err := newLANMDNSSocket(ctx, nic, iface.IP, true)
	if err != nil {
		return err
	}
	defer multicast.conn.Close()
	queries, err := newLANMDNSSocket(ctx, nic, iface.IP, false)
	if err != nil {
		return err
	}
	defer queries.conn.Close()
	var readers sync.WaitGroup
	read := func(socket *lanMDNSSocket, done chan<- error) {
		defer readers.Done()
		buf := make([]byte, 9000)
		for ctx.Err() == nil {
			_ = socket.conn.SetReadDeadline(time.Now().Add(time.Second))
			n, index, from, err := socket.read(buf)
			if err != nil {
				if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
					continue
				}
				done <- err
				return
			}
			udp, ok := from.(*net.UDPAddr)
			if !ok || index != iface.Index || iface.Net == nil || !iface.Net.Contains(udp.IP) {
				continue
			}
			var msg dns.Msg
			if msg.Unpack(buf[:n]) != nil {
				continue
			}
			if msg.Response {
				if udp.Port != 5353 {
					continue
				}
				b.cache.Observe(iface, udp.IP, &msg, time.Now())
				continue
			}
			response := AnswerMDNS(&msg, b.publicationRecords(iface, time.Now(), addresses...))
			if response == nil {
				continue
			}
			dest := net.Addr(multicast.group)
			if udp.Port != 5353 {
				dest = udp
			}
			for _, question := range msg.Question {
				if question.Qclass&0x8000 != 0 {
					dest = udp
					break
				}
			}
			if wire, err := packMDNSResponse(response, udp.Port != 5353); err == nil {
				_ = socket.write(wire, dest)
			}
		}
		done <- nil
	}
	done := make(chan error, 2)
	readers.Add(2)
	go read(multicast, done)
	go read(queries, done)
	defer func() { _ = queries.conn.Close(); _ = multicast.conn.Close(); readers.Wait() }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	nextQuery := time.Time{}
	nextRefresh := time.Time{}
	projection := &MDNSBridge{projected: make(map[string]dns.RR)}
	send := func(records []dns.RR) {
		packets, err := packMDNSAnnouncements(records)
		if err != nil {
			return
		}
		for _, packet := range packets {
			_ = multicast.write(packet, multicast.group)
		}
	}
	defer func() { send(projection.projectionGoodbyes(nil)) }()
	for {
		now := time.Now()
		current := b.publicationRecords(iface, now, addresses...)
		added, gone := projection.projectionDelta(current)
		send(gone)
		if !now.Before(nextRefresh) {
			added = current
			nextRefresh = now.Add(announcementRefreshInterval(current))
		}
		send(added)
		if !now.Before(nextQuery) {
			nextQuery = now.Add(5 * time.Second)
			for _, typ := range b.queryTypes(iface, now) {
				q := new(dns.Msg)
				q.SetQuestion(typ+".local.", dns.TypePTR)
				q.Question[0].Qclass |= 0x8000
				q.RecursionDesired = false
				packet, err := q.Pack()
				if err != nil {
					continue
				}
				if err := queries.write(packet, multicast.group); err != nil {
					return fmt.Errorf("LAN mDNS query on %s: %w", iface.Name, err)
				}
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				return err
			}
			return nil
		case <-ticker.C:
		}
	}
}
