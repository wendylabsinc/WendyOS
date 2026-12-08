package commands

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// A repeat discovery lists a device from the discovery cache as soon as its
// probe answers, before or without hearing its advertisement. A Closed device
// this computer holds a key for must still be a Closed row then, in the table
// and in JSON.
func TestDiscoverShowsCachedClosedDeviceAsClosed(t *testing.T) {
	setTempConfig(t, &config.Config{})
	forbidPlaintext(t)
	owner := useLocalKey(t)
	host, portStr, _ := net.SplitHostPort(startLocalOnlyAgent(t, owner))
	port, _ := strconv.Atoi(portStr)

	setPinCache(t)
	cache, err := deviceCacheLoadFn()
	if err != nil {
		t.Fatal(err)
	}
	// What the first discovery stored from the device's advertisement.
	now := time.Now()
	cache.Replace(discoverycache.EntryFromDevice(models.LANDevice{
		ID: "box-id", DisplayName: "box", IPAddress: host, Port: port, Access: "closed", IsWendyDevice: true,
	}), now)
	if err := cache.Flush(now); err != nil {
		t.Fatal(err)
	}
	cache, err = deviceCacheLoadFn()
	if err != nil {
		t.Fatal(err)
	}
	fresh := cache.Fresh(time.Now())
	if len(fresh) != 1 {
		t.Fatalf("cached devices = %+v, want the one seeded", fresh)
	}

	row, err := lanProber(ladderCtx(t), fresh[0].Device())
	if err != nil {
		t.Fatal(err)
	}
	collection := &models.DevicesCollection{LANDevices: []models.LANDevice{row}}

	table := ansi.Strip(renderDeviceTable(collection))
	var rowLine string
	for _, line := range strings.Split(table, "\n") {
		if strings.Contains(line, "box") {
			rowLine = strings.TrimSpace(line)
			break
		}
	}
	if !strings.HasPrefix(rowLine, tui.GlyphClosed) || !strings.Contains(table, tui.LegendClosed) {
		t.Errorf("table does not mark the cached device Closed:\n%s", table)
	}

	data, err := json.Marshal(collection)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"access":"closed"`) {
		t.Errorf("JSON lost the access shape: %s", data)
	}
}
