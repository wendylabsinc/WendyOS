package data

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats"
)

func newTelemetrySampler() func() map[string]any {
	if runtime.GOOS != "linux" {
		return telemetryValues
	}
	return hostTelemetrySampler(os.DirFS("/"), telemetryValues)
}

// Each selected episode owns a CPU baseline and a list of host sensor paths.
// Prime the counters at open so the first tick measures that episode's first
// second. All reads run on the existing sampler, outside the manager lock.
func hostTelemetrySampler(files fs.FS, sysinfo func() map[string]any) func() map[string]any {
	previous := readTelemetryCPU(files)
	zones := telemetryTemperatureZones(files)
	return func() map[string]any {
		values := sysinfo()
		current := readTelemetryCPU(files)
		if previous.TotalJiffies > 0 && current.TotalJiffies > previous.TotalJiffies && current.IdleJiffies >= previous.IdleJiffies {
			total := current.TotalJiffies - previous.TotalJiffies
			idle := current.IdleJiffies - previous.IdleJiffies
			if idle <= total {
				values["cpu_percent"] = 100 * float64(total-idle) / float64(total)
			}
		}
		previous = current
		if total, ok := values["memory_total_bytes"].(uint64); ok && total > 0 {
			if available, ok := telemetryAvailableMemory(files); ok && available <= total {
				values["memory_available_bytes"] = available
				values["memory_used_bytes"] = total - available
			}
		}
		if load, ok := telemetryGPU(files); ok {
			values["gpu_percent"] = load
		}
		if temp, ok := zones.temperature(files); ok {
			values["temperature_c"] = temp
		}
		return values
	}
}

// Aggregate CPU and MemAvailable are at the beginning of their proc files.
// Ignore an incomplete final line when the file exceeds the read limit.
func telemetryFile(files fs.FS, name string) []byte {
	f, err := files.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	const limit = 4096
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil
	}
	if len(b) == limit {
		b = b[:bytes.LastIndexByte(b, '\n')+1]
	}
	return b
}

func readTelemetryCPU(files fs.FS) hoststats.CPUSample {
	line, _, _ := bytes.Cut(telemetryFile(files, "proc/stat"), []byte("\n"))
	// Require at least user, nice, system and idle. An unreadable or broken
	// row clears the baseline rather than attributing a long delta to a tick.
	if len(bytes.Fields(line)) < 5 {
		return hoststats.CPUSample{}
	}
	cpu, err := hoststats.ParseProcStat(line)
	if err != nil || cpu.IdleJiffies > cpu.TotalJiffies {
		return hoststats.CPUSample{}
	}
	return cpu
}

func telemetryAvailableMemory(files fs.FS) (uint64, bool) {
	// ParseMemInfo represents both absent and genuinely exhausted memory
	// as zero. Only report an explicit MemAvailable value, including zero.
	for line := range bytes.Lines(telemetryFile(files, "proc/meminfo")) {
		if rest, ok := bytes.CutPrefix(line, []byte("MemAvailable:")); ok {
			fields := bytes.Fields(rest)
			if len(fields) != 2 || string(fields[1]) != "kB" {
				break
			}
			kb, err := strconv.ParseUint(string(fields[0]), 10, 54)
			return kb * 1024, err == nil
		}
	}
	return 0, false
}

// The Jetson nvgpu driver reports load in tenths of a percent. DRM drivers
// exposing gpu_busy_percent report whole percent. Take a single point sample
// of the first supported GPU without launching a vendor tool or waiting for it.
func telemetryGPU(files fs.FS) (float64, bool) {
	for _, source := range [...]struct {
		path  string
		scale uint64
	}{
		{"sys/devices/platform/17000000.gpu/load", 10},
		{"sys/devices/platform/gpu.0/load", 10},
		{"sys/devices/gpu.0/load", 10},
		{"sys/class/drm/card0/device/gpu_busy_percent", 1},
		{"sys/class/drm/card1/device/gpu_busy_percent", 1},
	} {
		load, err := strconv.ParseUint(string(bytes.TrimSpace(telemetryFile(files, source.path))), 10, 16)
		if err == nil && load <= 100*source.scale {
			return float64(load) / float64(source.scale), true
		}
	}
	return 0, false
}

// Prefer CPU package sensors, then SoC and junction zones. Other thermal
// devices, including batteries and remote robot sensors, don't measure host
// CPU temperature. Only names are retained, never an old temperature.
type telemetryZones [3][]string

func telemetryTemperatureZones(files fs.FS) telemetryZones {
	var zones telemetryZones
	const root = "sys/class/thermal"
	dir, err := files.Open(root)
	if err != nil {
		return zones
	}
	defer dir.Close()
	d, ok := dir.(fs.ReadDirFile)
	if !ok {
		return zones
	}
	entries, _ := d.ReadDir(128)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "thermal_zone") {
			continue
		}
		path := root + "/" + e.Name()
		name := strings.ToLower(string(bytes.TrimSpace(telemetryFile(files, path+"/type"))))
		switch {
		case strings.HasPrefix(name, "cpu"), name == "x86_pkg_temp":
			zones[0] = append(zones[0], path+"/temp")
		case strings.HasPrefix(name, "soc"):
			zones[1] = append(zones[1], path+"/temp")
		case name == "tj-thermal", name == "tj-therm":
			zones[2] = append(zones[2], path+"/temp")
		}
	}
	return zones
}

func (zones telemetryZones) temperature(files fs.FS) (float64, bool) {
	for _, group := range zones {
		var hottest uint64
		for _, path := range group {
			milli, err := strconv.ParseUint(string(bytes.TrimSpace(telemetryFile(files, path))), 10, 32)
			if err == nil && milli > hottest && milli <= 150000 {
				hottest = milli
			}
		}
		if hottest > 0 {
			return float64(hottest) / 1000, true
		}
	}
	return 0, false
}
