package commands

import (
	"fmt"
	"math"
	"strings"

	"github.com/wendylabsinc/wendy/go/telemetry"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

func networkByteSize(bytes float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	i := 0
	for bytes >= 1024 && i < len(units)-1 {
		bytes /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f %s", bytes, units[i])
	}
	return fmt.Sprintf("%.1f %s", bytes, units[i])
}

func networkRate(rate *float64) string {
	if rate == nil || math.IsNaN(*rate) || math.IsInf(*rate, 0) {
		return "—"
	}
	return networkByteSize(*rate) + "/s"
}

func networkSummaryLines(traffic *telemetry.NetworkTraffic) []string {
	if traffic == nil {
		return []string{"Network: unavailable on this agent"}
	}
	var lines []string
	rowText := func(row telemetry.NetworkTrafficRow) string {
		return fmt.Sprintf("NET %s: ↓ %s  ↑ %s  total ↓ %s ↑ %s", tui.StripControl(row.Name), networkRate(row.ReceiveBytesPerSecond), networkRate(row.SendBytesPerSecond), networkByteSize(float64(row.ReceivedBytes)), networkByteSize(float64(row.SentBytes)))
	}
	for _, row := range traffic.Interfaces {
		if !row.Virtual && !row.Loopback {
			lines = append(lines, rowText(row))
		}
	}
	if traffic.InterfacesUnavailableReason != "" {
		lines = append(lines, "Network: "+tui.StripControl(traffic.InterfacesUnavailableReason))
	}
	if traffic.Agent != nil {
		lines = append(lines, rowText(*traffic.Agent))
	} else {
		lines = append(lines, "NET Wendy agent service: unavailable")
	}
	lines = append(lines, " Network totals since interface reset; agent IP totals since accounting began.")
	return lines
}

func networkSummary(prev, cur telemetry.Sample) string {
	return strings.Join(networkSummaryLines(telemetry.NetworkTrafficBetween(prev.Host.GetNetwork(), cur.Host.GetNetwork())), "\n")
}
