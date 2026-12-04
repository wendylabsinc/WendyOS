//go:build linux

package nanprovider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"go.uber.org/zap"
)

func TestNANRegulatoryScanUsesSamePHY(t *testing.T) {
	const inventory = "phy#2\n Interface wlan2\n type managed\nphy#0\n Interface wlan0\n type managed\n Unnamed/non-netdev interface\n type NAN\n"
	const world = "global\ncountry US: DFS-FCC\nphy#0 (self-managed)\ncountry 00: DFS-UNSET\nphy#2 (self-managed)\ncountry US: DFS-FCC\n"
	const passive = "* 2437.0 MHz [6] (22.0 dBm)\n* 5765.0 MHz [153] (22.0 dBm) (no IR)\n"
	for _, tc := range []struct {
		name, inventory, domains, info string
		scan                           bool
	}{
		{"cold", inventory, world, passive, true},
		{"global world only", inventory, strings.ReplaceAll(world, "country 00:", "country US:") + "global\ncountry 00:\n", passive, false},
		{"country on other PHY", inventory, strings.Replace(world, "phy#0 (self-managed)", "phy#4 (self-managed)", 1), passive, false},
		{"non-self-managed", inventory, strings.Replace(world, "phy#0 (self-managed)", "phy#0", 1), passive, false},
		{"usable", inventory, world, strings.Replace(passive, " (no IR)", "", 1), false},
		{"disabled", inventory, world, strings.TrimSpace(passive) + " (disabled)", false},
		{"DFS", inventory, world, strings.TrimSpace(passive) + " (radar detection)", false},
		{"other channel", inventory, world, strings.Replace(passive, "5765.0", "5745", 1), false},
		{"another NAN PHY", inventory + "phy#2\n Interface nan2\n type NAN\n", world, passive, false},
		{"multiple stations", inventory + " Interface wlan1\n type managed\n", world, passive, false},
		{"only unrelated station", strings.Replace(inventory, "type managed\n Unnamed", "type AP\n Unnamed", 1), world, passive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("INVENTORY", tc.inventory)
			t.Setenv("DOMAINS", tc.domains)
			t.Setenv("INFO", tc.info)
			log := filepath.Join(dir, "scan")
			t.Setenv("SCAN_LOG", log)
			for command, body := range map[string]string{
				"iw": `case "$*" in
dev) printf '%s' "$INVENTORY";;
"reg get") printf '%s' "$DOMAINS";;
"phy#0 info") printf '%s' "$INFO";;
*) exit 1;;
esac`,
				"nmcli": `printf '%s' "$*" > "$SCAN_LOG"`,
			} {
				if err := os.WriteFile(filepath.Join(dir, command), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			scanForNANRegulatoryDomain(t.Context(), 5765, zap.NewNop())
			got, err := os.ReadFile(log)
			if tc.scan {
				if err != nil || string(got) != "-t -f SSID device wifi list ifname wlan0 --rescan yes" {
					t.Fatalf("scan %q, error %v", got, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected scan %q, error %v", got, err)
			}
		})
	}
}

func TestNANScheduleRequestsRegulatoryRecoveryOnce(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		owned, high, rejected, recovered bool
		wantScans                        int
	}{
		{"high accepted", true, true, false, false, 0},
		{"shared", false, true, true, false, 0},
		{"low only", true, false, true, false, 0},
		{"recovered", true, true, true, true, 1},
		{"still unavailable", true, true, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var defaults *localmesh.NANSchedule
				s := nanSchedule{settings: defaults.Effective()}
				s.settings.HighBand.Channel = 153
				s.settings.HighBand.Enabled = tc.high
				scans := 0
				s.recoverHighBand = func(_ context.Context, frequency uint32) {
					if frequency != 5765 {
						t.Fatalf("recovery frequency %d", frequency)
					}
					scans++
				}
				err := s.apply(t.Context(), tc.owned, func(ctx context.Context, args ...string) error {
					if strings.Contains(strings.Join(args, " "), "5765:") && tc.rejected && !(scans > 0 && tc.recovered) {
						return errors.New("schedule unavailable")
					}
					return nil
				})
				if err != nil || scans != tc.wantScans {
					t.Fatalf("scans %d, error %v", scans, err)
				}
				if tc.owned && strings.Contains(s.detail, "channel 153") != (tc.high && (!tc.rejected || tc.recovered)) {
					t.Fatalf("active schedule %q", s.detail)
				}
			})
		})
	}
}
