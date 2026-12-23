package nanproxy

import (
	"bytes"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
)

// Discovery replies and termination events must arrive on one ordered socket.
// An app may never ATTACH, may DETACH, or may close its command socket while
// the session is live. Keep the agent's subscription independent of all three.
type discovery struct {
	conn    *net.UnixConn
	replies chan []byte
}

// serve serializes requests. Wait for the reply before admitting another
// command, so a timeout cannot misattribute a later handle.
func (p *Proxy) discover(client string, command []byte) error {
	address, unpin, err := pinSocket(client)
	if err != nil {
		return err
	}
	defer unpin()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return net.ErrClosed
	}
	d := p.discovery
	if d == nil {
		conn, err := p.dial("discovery")
		if err != nil {
			p.mu.Unlock()
			return err
		}
		d = &discovery{conn: conn, replies: make(chan []byte, 1)}
		p.discovery = d
		go p.readDiscovery(d)
		p.mu.Unlock()
		reply, err := d.request([]byte("ATTACH"))
		if err != nil || string(bytes.TrimSpace(reply)) != "OK" {
			p.stopDiscovery(d)
			return errors.New("cannot monitor discovery lifetimes")
		}
	} else {
		p.mu.Unlock()
	}
	reply, err := d.request(command)
	if err != nil {
		p.stopDiscovery(d)
		return err
	}
	return p.send(address, reply)
}

func (d *discovery) request(command []byte) ([]byte, error) {
	deadline := time.Now().Add(replyTimeout)
	if err := d.conn.SetWriteDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := d.conn.Write(command); err != nil {
		return nil, err
	}
	select {
	case reply, ok := <-d.replies:
		if !ok {
			return nil, net.ErrClosed
		}
		return reply, nil
	case <-time.After(time.Until(deadline)):
		return nil, errors.New("discovery reply timeout")
	}
}

func (p *Proxy) stopDiscovery(d *discovery) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discovery == d {
		closeUpstream(d.conn)
		p.discovery = nil
		clear(p.handles)
	}
}

func (p *Proxy) readDiscovery(d *discovery) {
	defer close(d.replies)
	defer p.stopDiscovery(d)
	buf := make([]byte, 16384)
	for {
		n, err := d.conn.Read(buf)
		if err != nil {
			return
		}
		msg := strings.TrimSpace(string(buf[:n]))
		if strings.HasPrefix(msg, "<") {
			_, event, _ := strings.Cut(msg, ">")
			fields := strings.Fields(event)
			if len(fields) < 2 {
				continue
			}
			var key string
			switch fields[0] {
			case "NAN-PUBLISH-TERMINATED":
				key = "publish_id="
			case "NAN-SUBSCRIBE-TERMINATED":
				key = "subscribe_id="
			default:
				continue
			}
			p.mu.Lock()
			if p.discovery == d {
				for _, field := range fields[1:] {
					if id, ok := strings.CutPrefix(field, key); ok {
						delete(p.handles, id)
					}
				}
			}
			p.mu.Unlock()
			continue
		}
		// Only ATTACH and discovery creation commands use this socket.
		if id, err := strconv.ParseUint(msg, 10, 32); err == nil && id > 0 {
			p.mu.Lock()
			if p.discovery == d {
				p.handles[msg] = true
			}
			p.mu.Unlock()
		}
		select {
		case d.replies <- bytes.Clone(buf[:n]):
		default:
			return // unexpected reply: discard ownership and reconnect
		}
	}
}
