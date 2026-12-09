package commands

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"golang.org/x/term"
)

type topologyPeer struct {
	label    string
	carriers []string
}

func topologyLabel(s string) string {
	return strings.TrimSpace(tui.StripControl(ansi.Strip(s)))
}

func topologyPlatform(platform, principal string) string {
	if _, err := meshoperator.ParsePrincipal(principal); err == nil {
		return "Wendy CLI"
	}
	switch platform {
	case "wendyos", "WendyOS":
		return "WendyOS"
	case "wendy-lite", "Lite":
		return "Lite"
	case "wendy-cli":
		return "Wendy CLI"
	default:
		return cmp.Or(topologyLabel(platform), "Unknown platform")
	}
}

// A single operator principal can own several installations. Match the same
// principal and instance in both the link table and the announcement directory.
func topologyNodes(snapshot *pb.LocalMeshTopology, reporter topologyReporter) (string, []topologyPeer) {
	type identity struct{ principal, device string }
	announcements := map[identity]*pb.LocalMeshAnnouncement{}
	for _, a := range snapshot.GetAnnouncements() {
		announcements[identity{a.GetPrincipal(), a.GetDeviceId()}] = a
	}
	self := cmp.Or(topologyLabel(reporter.hostname), topologyLabel(announcements[identity{snapshot.GetSelfPrincipal(), snapshot.GetSelfDeviceId()}].GetName()),
		topologyLabel(reporter.fallback), topologyLabel(snapshot.GetSelfDeviceId()), topologyLabel(snapshot.GetSelfMeshAddress()), "Unknown device")

	var peers []topologyPeer
	indices := map[identity]int{}
	for _, link := range snapshot.GetPeers() {
		if link == nil {
			continue
		}
		id := identity{link.GetPrincipal(), link.GetDeviceId()}
		announcement := announcements[id]
		name := cmp.Or(topologyLabel(announcement.GetName()), topologyLabel(id.device), topologyLabel(link.GetMeshAddress()), topologyLabel(id.principal), "Unknown peer")
		if id.device == "" {
			id.device = link.GetMeshAddress()
		}
		if id == (identity{}) {
			id.device = fmt.Sprintf("link %d", link.GetLinkId())
		}
		i, found := indices[id]
		if !found {
			i = len(peers)
			indices[id] = i
			peers = append(peers, topologyPeer{label: name + "\n" + topologyPlatform(announcement.GetPlatform(), link.GetPrincipal())})
		}
		carrier := topologyLabel(link.GetTransport())
		peers[i].carriers = append(peers[i].carriers, cmp.Or(topologyCarrierNames[carrier], carrier, "unknown"))
	}
	for _, p := range peers {
		slices.Sort(p.carriers)
	}
	slices.SortStableFunc(peers, func(a, b topologyPeer) int { return strings.Compare(a.label, b.label) })
	return self + "\n" + topologyPlatform(reporter.platform, snapshot.GetSelfPrincipal()), peers
}

var topologyCarrierNames = map[string]string{
	"ble": "BLE", "ethernet": "Ethernet", "espnow": "ESP-NOW",
	"infrastructure-wifi": "Wi-Fi", "nan": "Wi-Fi Aware", "quic": "QUIC",
	"tcp": "TCP", "tls-stream": "TLS stream", "usb": "USB",
}

func printTopologyGraph(w io.Writer, title string, peers []topologyPeer) error {
	width := 80
	if f, ok := w.(*os.File); ok {
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 0 {
			width = cols
		}
	}
	_, err := fmt.Fprintln(w, "\nDirect connections\n"+renderTopologyGraph(lipgloss.NewRenderer(w), width, title, peers))
	return err
}

// Give each link its own row and attachment on both boxes, including when
// several links have the same endpoints. Lip Gloss sizes and aligns the boxes.
func renderTopologyGraph(r *lipgloss.Renderer, width int, title string, peers []topologyPeer) string {
	box := r.NewStyle().Border(lipgloss.RoundedBorder()).Align(lipgloss.Center, lipgloss.Center)
	highlight := r.NewStyle().Foreground(tui.ColorPrimary)
	hub := box.Border(lipgloss.DoubleBorder()).Width(min(max(8, width/3-2), max(10, lipgloss.Width(title)+2)))
	if len(peers) == 0 {
		return highlight.Render(hub.Render(title)) + "\nNo direct peers observed."
	}

	twoWings := len(peers) > 1 && width >= 34
	wingWidth := max(8, width-hub.GetWidth()-2)
	if twoWings {
		wingWidth /= 2
	}
	edgeStyle := r.NewStyle().Foreground(tui.ColorInfo)
	// On a narrow terminal keep the entire carrier name in a numbered legend.
	keys := map[string]string{}
	var legend []string
	edgeLabel := func(carrier string) string {
		// Leave a peer box at least two columns wide, enough for one wide rune.
		if lipgloss.Width(carrier) <= min(max(3, wingWidth/2-2), wingWidth-8) {
			return carrier
		}
		if keys[carrier] == "" {
			keys[carrier] = fmt.Sprint(len(legend) + 1)
			legend = append(legend, keys[carrier]+"  "+carrier)
		}
		return keys[carrier]
	}

	var left, right topologyWing
	for i, p := range peers {
		onLeft := twoWings && i%2 == 0
		wing := &right
		if onLeft {
			wing = &left
		}
		wing.addPeer(box, edgeStyle, wingWidth, p, onLeft, edgeLabel)
	}
	height := max(lipgloss.Height(hub.Render(title)), len(left.lines), len(right.lines))
	center := strings.Split(hub.Height(height-2).Render(title), "\n")
	for i, line := range center {
		if left.connected(i, height) {
			line = "╢" + strings.TrimPrefix(line, "║")
		}
		if right.connected(i, height) {
			line = strings.TrimSuffix(line, "║") + "╟"
		}
		center[i] = highlight.Render(line)
	}
	diagram := lipgloss.JoinHorizontal(lipgloss.Top,
		left.render(r, height, lipgloss.Right), strings.Join(center, "\n"), right.render(r, height, lipgloss.Left))
	lines := strings.Split(diagram, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	if len(legend) > 0 {
		lines = append(lines, "")
		lines = append(lines, ansi.Hardwrap(strings.Join(legend, "\n"), width, false))
	}
	return strings.Join(lines, "\n")
}

type topologyWing struct {
	lines []string
	ports []bool
}

func (wing *topologyWing) addPeer(box, edgeStyle lipgloss.Style, width int, peer topologyPeer, left bool, edgeLabel func(string) string) {
	labels := make([]string, len(peer.carriers))
	labelWidth := 0
	for i, carrier := range peer.carriers {
		labels[i] = edgeLabel(carrier)
		labelWidth = max(labelWidth, lipgloss.Width(labels[i]))
	}
	// Reserve two columns for the border and four for the strokes and spaces
	// around the carrier label. Long device names wrap within the box.
	cellWidth := max(2, min(lipgloss.Width(peer.label)+2, width-labelWidth-6))
	node := box.Width(cellWidth).Height(len(labels)).Render(peer.label)
	lines := strings.Split(node, "\n")
	first := (len(lines) - len(labels)) / 2
	for i, line := range lines {
		link := i - first
		connected := link >= 0 && link < len(labels)
		branch := strings.Repeat(" ", labelWidth+4)
		if connected {
			label := labels[link]
			branch = "─ " + edgeStyle.Render(label) + " " + strings.Repeat("─", labelWidth-lipgloss.Width(label)+1)
			if left {
				line = strings.TrimSuffix(line, "│") + "├"
			} else {
				line = "┤" + strings.TrimPrefix(line, "│")
			}
		}
		if left {
			line += branch
		} else {
			line = branch + line
		}
		wing.lines = append(wing.lines, line)
		wing.ports = append(wing.ports, connected)
	}
}

func (wing topologyWing) connected(row, height int) bool {
	i := row - (height-len(wing.lines))/2
	return i >= 0 && i < len(wing.ports) && wing.ports[i]
}

func (wing topologyWing) render(r *lipgloss.Renderer, height int, align lipgloss.Position) string {
	width := lipgloss.Width(strings.Join(wing.lines, "\n"))
	top := (height - len(wing.lines)) / 2
	lines := make([]string, height)
	for i, line := range wing.lines {
		lines[top+i] = r.PlaceHorizontal(width, align, line)
	}
	return strings.Join(lines, "\n")
}
