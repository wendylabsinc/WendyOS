//go:build linux

package nanprovider

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/nmcli"
	"go.uber.org/zap"
)

// A profileless station may have no reason to scan after boot. Some radios
// learn their regulatory domain from nearby APs. Request one normal scan
// before retrying a rejected schedule on such a radio. The driver and
// supplicant still decide whether the requested channel can be used.
func scanForNANRegulatoryDomain(parent context.Context, frequency uint32, logger *zap.Logger) {
	ctx, cancel := context.WithTimeout(parent, 18*time.Second)
	defer cancel()
	inventory, err := exec.CommandContext(ctx, "iw", "dev").Output()
	if err != nil {
		return
	}
	phy, station := nanManagedStation(string(inventory))
	if station == "" {
		return
	}
	domains, err := exec.CommandContext(ctx, "iw", "reg", "get").Output()
	if err != nil || !worldManagedPHY(string(domains), phy) {
		return
	}
	info, err := exec.CommandContext(ctx, "iw", phy, "info").Output()
	if err != nil || !passiveNANFrequency(string(info), frequency) {
		return
	}
	logger.Info("scanning station to learn the Wi-Fi Aware radio domain", zap.String("interface", station), zap.Uint32("frequency_mhz", frequency))
	// The list form waits for scan completion. Scan only the managed
	// interface on the NAN PHY and discard the SSIDs.
	if err := nmcli.Command(ctx, "nmcli", "-t", "-f", "SSID", "device", "wifi", "list", "ifname", station, "--rescan", "yes").Run(); err != nil {
		logger.Debug("Wi-Fi Aware regulatory scan failed", zap.Error(err))
	}
}

// iw dev can report the NAN management wdev without a netdev name. Match
// the interface types within each PHY and skip ambiguous inventories.
func nanManagedStation(inventory string) (phy, station string) {
	var current, iface string
	stations := make(map[string][]string)
	for line := range strings.SplitSeq(inventory, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "phy#"):
			current, iface = line, ""
		case strings.HasPrefix(line, "Interface "):
			iface = strings.TrimPrefix(line, "Interface ")
		case line == "Unnamed/non-netdev interface":
			iface = ""
		case line == "type NAN" && current != "":
			if phy != "" && phy != current {
				return "", ""
			}
			phy = current
		case line == "type managed" && current != "" && iface != "":
			stations[current] = append(stations[current], iface)
		}
	}
	if len(stations[phy]) != 1 {
		return "", ""
	}
	return phy, stations[phy][0]
}

func worldManagedPHY(domains, phy string) bool {
	within := false
	for line := range strings.SplitSeq(domains, "\n") {
		line = strings.TrimSpace(line)
		if line == "global" || strings.HasPrefix(line, "phy#") {
			within = line == phy+" (self-managed)"
		} else if within && strings.HasPrefix(line, "country ") {
			return strings.HasPrefix(line, "country 00:")
		}
	}
	return false
}

func passiveNANFrequency(info string, frequency uint32) bool {
	for line := range strings.SplitSeq(info, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "*" || fields[2] != "MHz" {
			continue
		}
		mhz, err := strconv.ParseFloat(fields[1], 64)
		if err == nil && mhz == float64(frequency) {
			return strings.Contains(line, "(no IR)") && !strings.Contains(line, "(disabled)") && !strings.Contains(line, "(radar detection)")
		}
	}
	return false
}
