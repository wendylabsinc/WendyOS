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
	"errors"
	"fmt"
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
// each costs the agent a socket and a goroutine. The least recently used one
// is dropped to admit another.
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
}

// relay is the proxy's own connection to wpa_supplicant on behalf of one of the
// app's sockets. wpa_supplicant answers, and sends events after ATTACH, to
// whoever sent the command, so each app socket needs its own.
type relay struct {
	upstream *net.UnixConn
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
	p := &Proxy{cfg: cfg, conn: conn, clients: make(map[string]*relay)}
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
		command := string(buf[:n])
		if reason := refusal(command, p.cfg.NDI); reason != "" {
			p.cfg.Logger.Debug("nan: refused an app's control command", zap.String("ndi", p.cfg.NDI), zap.String("reason", reason))
			_ = p.reply(from.Name, []byte("FAIL\n"))
			continue
		}
		if err := p.forward(from.Name, buf[:n]); err != nil {
			p.cfg.Logger.Debug("nan: could not relay an app's control command", zap.String("ndi", p.cfg.NDI), zap.Error(err))
			_ = p.reply(from.Name, []byte("FAIL\n"))
		}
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
// sends to keep its connection: everything else on the socket belongs to the
// daemon or to the radio as a whole.
var sessionCommands = map[string]bool{
	"PING": true, "ATTACH": true, "DETACH": true, "LEVEL": true,
	"NAN_STATUS": true, "NAN_PEER_INFO": true,
	"NAN_PUBLISH": true, "NAN_UPDATE_PUBLISH": true, "NAN_CANCEL_PUBLISH": true,
	"NAN_SUBSCRIBE": true, "NAN_CANCEL_SUBSCRIBE": true, "NAN_TRANSMIT": true,
	"NAN_SCHED_CONFIG_MAP": true,
	"NAN_NDP_REQUEST":      true, "NAN_NDP_RESPONSE": true, "NAN_NDP_TERMINATE": true,
}

// refusal returns why command may not be passed on, or "" when it may.
func refusal(command, ndi string) string {
	// wpa_supplicant reads a command up to its first NUL. Refusing these means
	// what is checked here is exactly what it will parse.
	if strings.ContainsAny(command, "\x00\r\n") {
		return "control characters in command"
	}
	verb, arguments, _ := strings.Cut(command, " ")
	if !sessionCommands[verb] {
		return "not a session command"
	}
	// A data path is set up on a named interface. It must be the app's own:
	// the mesh and other apps have theirs on the same radio.
	named := false
	for _, argument := range strings.Fields(arguments) {
		if value, ok := strings.CutPrefix(argument, "ndi="); ok {
			if value != ndi {
				return "data interface is not this app's"
			}
			named = true
		}
	}
	opensDataPath := verb == "NAN_NDP_REQUEST" || (verb == "NAN_NDP_RESPONSE" && strings.HasPrefix(arguments, "accept"))
	if opensDataPath && !named {
		return "data path names no interface"
	}
	return ""
}

// forward sends command to wpa_supplicant from the relay that belongs to
// client, starting one when this is the client's first command.
func (p *Proxy) forward(client string, command []byte) error {
	p.mu.Lock()
	r := p.clients[client]
	if r == nil {
		if len(p.clients) >= maxClients {
			oldest := ""
			for name, c := range p.clients {
				if oldest == "" || c.used.Before(p.clients[oldest].used) {
					oldest = name
				}
			}
			p.dropLocked(oldest)
		}
		p.nextID++
		local := &net.UnixAddr{Name: filepath.Join(p.cfg.UpstreamDir, strconv.Itoa(p.nextID)), Net: "unixgram"}
		upstream, err := net.DialUnix("unixgram", local, &net.UnixAddr{Name: p.cfg.Upstream, Net: "unixgram"})
		if err != nil {
			p.mu.Unlock()
			return err
		}
		r = &relay{upstream: upstream}
		p.clients[client] = r
		go p.relayReplies(client, r)
	}
	r.used = time.Now()
	p.mu.Unlock()

	_, err := r.upstream.Write(command)
	if err != nil {
		p.drop(client, r)
	}
	return err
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
		if err := p.reply(client, buf[:n]); err != nil {
			p.drop(client, r)
			return
		}
	}
}

// reply sends data to the socket the app bound at client.
func (p *Proxy) reply(client string, data []byte) error {
	// The app can replace its socket with a symlink to another datagram
	// socket on the host, so that what wpa_supplicant says is delivered there.
	// ponytail: a check then a send, so a swap between the two still wins
	// once. Pin the socket with an O_PATH descriptor if that ever matters.
	info, err := os.Lstat(client)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not a socket", client)
	}
	p.replyMu.Lock()
	defer p.replyMu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(replyTimeout))
	_, err = p.conn.WriteToUnix(data, &net.UnixAddr{Name: client, Net: "unixgram"})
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
}
