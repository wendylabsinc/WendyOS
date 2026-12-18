// Package nanproxy stands between an app with the nan entitlement and
// wpa_supplicant's control socket for the Wi-Fi Aware interface.
//
// That socket is not a Wi-Fi Aware API. It is the daemon's whole control
// interface for the interface: the same socket terminates wpa_supplicant, sets
// its configuration and sends vendor commands to the radio. The proxy gives an
// app a socket that speaks the same datagram protocol and passes on only the
// commands an app's own discovery and data paths need.
package nanproxy

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Config describes one app's proxy.
type Config struct {
	// SocketPath is where the proxy listens; the app sends its commands here.
	SocketPath string
	// ClientDir is the directory, at the same path on the host and in the
	// container, where the app binds the sockets it is answered on.
	ClientDir string
	// UpstreamDir is a directory of the agent's own, for the sockets
	// wpa_supplicant answers the proxy on.
	UpstreamDir string
	// Upstream is wpa_supplicant's control socket for the Wi-Fi Aware interface.
	Upstream string
	// NDI is the app's data interface, the only one its data paths may use.
	NDI    string
	Logger *zap.Logger
}

// maxClients bounds the reply sockets one app can have open through the proxy;
// each costs the agent two descriptors and a goroutine. The least recently
// used one is dropped to admit another.
const maxClients = 16

// replyTimeout bounds a send to an app that is not reading its socket.
const replyTimeout = time.Second

// Proxy is one app's running relay.
type Proxy struct {
	cfg  Config
	conn *net.UnixConn

	replyMu sync.Mutex // serializes replies, which share conn's write deadline

	mu      sync.Mutex
	clients map[string]*relay // by the path the app bound
	nextID  int
	// handles are the discovery handles this app's own publish and subscribe
	// calls were given. wpa_supplicant lets any client cancel, update or send
	// as any handle, and the mesh's are on the same interface.
	handles map[string]bool
}

// relay is the proxy's own connection to wpa_supplicant on behalf of one of the
// app's sockets. wpa_supplicant answers, and sends events after ATTACH, to
// whoever sent the command, so each app socket needs its own.
type relay struct {
	upstream *net.UnixConn
	address  string // the app's socket, pinned; see pinSocket
	unpin    func()
	pending  []string // commands awaiting their reply, oldest first
	used     time.Time
}

// Start listens on cfg.SocketPath and relays until Close.
func Start(cfg Config) (*Proxy, error) {
	if err := os.MkdirAll(cfg.UpstreamDir, 0o700); err != nil {
		return nil, err
	}
	// A stale socket from an earlier run; Remove never follows a symlink.
	if err := os.Remove(cfg.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: cfg.SocketPath, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	p := &Proxy{cfg: cfg, conn: conn, clients: make(map[string]*relay), handles: make(map[string]bool)}
	go p.serve()
	return p, nil
}

// Close stops the proxy and removes its sockets.
func (p *Proxy) Close() error {
	err := p.conn.Close()
	p.mu.Lock()
	for client := range p.clients {
		p.dropLocked(client)
	}
	p.mu.Unlock()
	_ = os.Remove(p.cfg.SocketPath)
	return err
}

func (p *Proxy) serve() {
	buf := make([]byte, 8192)
	for {
		n, from, err := p.conn.ReadFromUnix(buf)
		if err != nil {
			return // closed
		}
		// An unbound sender has no address to answer, and one bound elsewhere
		// has an address the agent must not send to.
		if from == nil || !p.ownsClient(from.Name) {
			continue
		}
		verb, reason := p.check(string(buf[:n]))
		if reason == "" {
			if err := p.forward(from.Name, verb, buf[:n]); err == nil {
				continue
			} else {
				reason = err.Error()
			}
		}
		p.cfg.Logger.Debug("nan: an app's control command was not passed on",
			zap.String("ndi", p.cfg.NDI), zap.String("command", verb), zap.String("reason", reason))
		p.refuse(from.Name)
	}
}

// ownsClient reports whether path is a socket name directly inside the app's
// client directory. A reply is sent to that path as the host resolves it, so
// nothing else is a place the agent may send to.
func (p *Proxy) ownsClient(path string) bool {
	return path != "" && filepath.Clean(path) == path && filepath.Dir(path) == p.cfg.ClientDir
}

// sessionCommands are the commands an app needs for its own discovery,
// follow-up messages and data paths, plus what a control-interface client
// sends to keep its connection. Everything else on the socket belongs to the
// daemon or to the radio as a whole.
//
// NAN_SCHED_CONFIG_MAP is the exception that is radio-wide: a data path needs
// a schedule, and on a device where Wendy Net is not using Wi-Fi Aware nothing
// else sets one.
var sessionCommands = map[string]bool{
	"PING": true, "ATTACH": true, "DETACH": true, "LEVEL": true,
	"NAN_STATUS": true, "NAN_PEER_INFO": true,
	"NAN_PUBLISH": true, "NAN_UPDATE_PUBLISH": true, "NAN_CANCEL_PUBLISH": true,
	"NAN_SUBSCRIBE": true, "NAN_CANCEL_SUBSCRIBE": true, "NAN_TRANSMIT": true,
	"NAN_SCHED_CONFIG_MAP": true,
	"NAN_NDP_REQUEST":      true, "NAN_NDP_RESPONSE": true, "NAN_NDP_TERMINATE": true,
}

// handleParameter names the parameter that carries a discovery handle, for the
// commands that act on one.
var handleParameter = map[string]string{
	"NAN_UPDATE_PUBLISH":   "publish_id",
	"NAN_CANCEL_PUBLISH":   "publish_id",
	"NAN_CANCEL_SUBSCRIBE": "subscribe_id",
	"NAN_TRANSMIT":         "handle",
	"NAN_NDP_REQUEST":      "handle",
	"NAN_NDP_RESPONSE":     "handle",
}

// check returns the command's verb and why it may not be passed on, or "" when
// it may.
func (p *Proxy) check(command string) (verb, reason string) {
	// One reading only: words separated by single spaces, nothing after a
	// NUL. Then what is checked here is what wpa_supplicant parses, however
	// it treats the spacing this refuses.
	words := strings.Fields(command)
	if len(words) == 0 || strings.ContainsRune(command, 0) || strings.Join(words, " ") != command {
		return "", "not a single-spaced command"
	}
	verb = words[0]
	if !sessionCommands[verb] {
		return verb, "not a session command"
	}
	parameters := make(map[string]string)
	for _, word := range words[1:] {
		key, value, ok := strings.Cut(word, "=")
		if !ok {
			continue
		}
		if _, repeated := parameters[key]; repeated {
			return verb, "repeated parameter " + key
		}
		parameters[key] = value
	}

	// Rejecting a data path names neither a handle nor an interface.
	rejects := verb == "NAN_NDP_RESPONSE" && len(words) > 1 && words[1] == "reject"

	// A data path is set up on a named interface. It must be the app's own:
	// the mesh and other apps have theirs on the same radio.
	ndi, named := parameters["ndi"]
	opensDataPath := verb == "NAN_NDP_REQUEST" || (verb == "NAN_NDP_RESPONSE" && !rejects)
	if (named && ndi != p.cfg.NDI) || (opensDataPath && !named) {
		return verb, "data interface is not this app's"
	}

	if parameter, acts := handleParameter[verb]; acts && !rejects {
		p.mu.Lock()
		owned := p.handles[parameters[parameter]]
		p.mu.Unlock()
		if !owned {
			return verb, "discovery handle is not this app's"
		}
	}
	return verb, ""
}

// forward sends command to wpa_supplicant from the relay that belongs to
// client, starting one when this is the client's first command.
func (p *Proxy) forward(client, verb string, command []byte) error {
	p.mu.Lock()
	r := p.clients[client]
	if r == nil {
		var err error
		if r, err = p.startRelayLocked(client); err != nil {
			p.mu.Unlock()
			return err
		}
	}
	r.used = time.Now()
	r.pending = append(r.pending, verb)
	if verb == "NAN_CANCEL_PUBLISH" || verb == "NAN_CANCEL_SUBSCRIBE" {
		// wpa_supplicant may give the number to someone else next.
		for _, word := range strings.Fields(string(command))[1:] {
			if _, handle, ok := strings.Cut(word, "_id="); ok {
				delete(p.handles, handle)
			}
		}
	}
	p.mu.Unlock()

	_, err := r.upstream.Write(command)
	if err != nil {
		p.drop(client, r)
	}
	return err
}

func (p *Proxy) startRelayLocked(client string) (*relay, error) {
	if len(p.clients) >= maxClients {
		oldest := ""
		for name, c := range p.clients {
			if oldest == "" || c.used.Before(p.clients[oldest].used) {
				oldest = name
			}
		}
		p.dropLocked(oldest)
	}
	address, unpin, err := pinSocket(client)
	if err != nil {
		return nil, err
	}
	p.nextID++
	local := &net.UnixAddr{Name: filepath.Join(p.cfg.UpstreamDir, strconv.Itoa(p.nextID)), Net: "unixgram"}
	upstream, err := net.DialUnix("unixgram", local, &net.UnixAddr{Name: p.cfg.Upstream, Net: "unixgram"})
	if err != nil {
		unpin()
		return nil, err
	}
	r := &relay{upstream: upstream, address: address, unpin: unpin}
	p.clients[client] = r
	go p.relayReplies(client, r)
	return r, nil
}

// relayReplies passes everything wpa_supplicant sends this relay, replies and
// events alike, to the client it belongs to, until either end goes away.
func (p *Proxy) relayReplies(client string, r *relay) {
	buf := make([]byte, 16384)
	for {
		n, err := r.upstream.Read(buf)
		if err != nil {
			return // dropped, or the proxy closed
		}
		// An event starts with its priority, "<3>"; anything else answers the
		// oldest command still waiting on this socket.
		if !bytes.HasPrefix(buf[:n], []byte("<")) {
			p.noteReply(r, string(buf[:n]))
		}
		if err := p.send(r.address, buf[:n]); err != nil {
			p.drop(client, r)
			return
		}
	}
}

// noteReply records the handle a publish or subscribe was given.
func (p *Proxy) noteReply(r *relay, reply string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(r.pending) == 0 {
		return
	}
	verb := r.pending[0]
	r.pending = r.pending[1:]
	if verb != "NAN_PUBLISH" && verb != "NAN_SUBSCRIBE" {
		return
	}
	handle := strings.TrimSpace(reply)
	if id, err := strconv.ParseUint(handle, 10, 32); err == nil && id > 0 {
		p.handles[handle] = true
	}
}

// refuse answers a command that was not passed on, as wpa_supplicant answers
// one it rejects.
func (p *Proxy) refuse(client string) {
	address, unpin, err := pinSocket(client)
	if err != nil {
		return
	}
	defer unpin()
	_ = p.send(address, []byte("FAIL\n"))
}

func (p *Proxy) send(address string, data []byte) error {
	p.replyMu.Lock()
	defer p.replyMu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(replyTimeout))
	_, err := p.conn.WriteToUnix(data, &net.UnixAddr{Name: address, Net: "unixgram"})
	return err
}

func (p *Proxy) drop(client string, r *relay) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients[client] == r {
		p.dropLocked(client)
	}
}

func (p *Proxy) dropLocked(client string) {
	r := p.clients[client]
	if r == nil {
		return
	}
	delete(p.clients, client)
	local := r.upstream.LocalAddr().String()
	_ = r.upstream.Close()
	_ = os.Remove(local)
	r.unpin()
}
